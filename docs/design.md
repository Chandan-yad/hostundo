# Design

## The problem

AI coding agents (Claude Code, Codex, Cursor, Gemini CLI) are now run over SSH on real servers.
When one goes wrong, the damage is rarely in the project's files. In
[openai/codex#59060](https://github.com/openai/codex/issues/59060) (546 👍) an agent asked to reboot a
server broke its mounts, its systemd units and its containers, and cost the owner more than $10,000.

The undo tools that exist watch files: agent checkpoints restore edited files, and
[`try`](https://github.com/binpash/try) runs one command in an overlay filesystem. But `systemctl` asks
PID 1 over D-Bus, `docker` asks the daemon over a socket, and `mount` changes kernel state. Those
changes happen outside any file sandbox, so a file-level undo never sees them.

hostundo records what the host *is* (services, containers, mounts, packages, config files, listening
ports) before the agent starts, shows what changed in plain words afterwards, and builds an undo plan.

## Flow

```
sudo hostundo snap -label before-agent      # record the host
... the agent works ...
sudo hostundo diff                          # what changed, in plain words
sudo hostundo restore                       # the undo plan (dry run)
sudo hostundo restore -apply                # run it, then re-check
```

## Data model

A snapshot is a map of **sections** (one per collector) to **items** (a stable key such as a unit
name, a container name, a mount point or a path) to **fields** (flat strings). The diff engine is
generic: an item is added, removed or changed, and a changed item lists the fields that differ.

Each collector lives in one file of `internal/collect` and does two things: `Collect` the live state,
and turn a change back into `Restore` steps. Adding support for a new kind of state means adding one
file.

| Section | Source | Key | Undo |
|---|---|---|---|
| `files` | `/etc`, `/var/spool/cron` (content kept for files up to 4 MiB) | path | write the saved content back, fix mode and owner |
| `mounts` | `/proc/self/mountinfo`, real filesystems only | mount point | `mount` / `umount` |
| `packages` | `dpkg-query` or `rpm` | package | `apt-get` / `dnf` install or remove |
| `sysctl` | allowlisted keys read from `/proc/sys` | dotted sysctl key | write the recorded value for changed allowlisted keys |
| `systemd` | `systemctl list-unit-files` and `list-units` | unit | `enable`, `disable`, `mask`, `restart`, `stop` |
| `docker` | `docker inspect` of every container | container name | `docker start`, `docker compose up`, `docker run` |
| `docker-volumes` | `docker volume ls` | volume | none: deleted data is reported, never faked |
| `ports` | `/proc/net/tcp`, `/proc/net/tcp6` | `tcp/addr:port` | none: this is a symptom, the cause is in another section |

Every undo step has a risk level: **safe** (puts back exactly what was there, such as a file or a
`systemctl enable`), **review** (works most of the time but can have side effects, such as a package
downgrade or a container re-create), or **manual** (hostundo only explains what to do).

## Threat model

hostundo protects a host from an agent's **mistakes**. It does not protect it from an agent that is
**trying** to cause harm with root access: such an agent can delete `/var/lib/hostundo` too. Keep a
copy off the host if that matters to you.

What hostundo guarantees:

1. **Its output never contains secret values.** `diff` and `restore` print that a container's
   `DB_PASSWORD` changed, never its value, and never print file contents. Showing the output to an AI
   agent is therefore safe.
2. **Snapshots are readable by root only.** They hold copies of `/etc/shadow` and container
   environment variables. The store is `/var/lib/hostundo` (mode `0700`, files `0600`). hostundo
   refuses to use it if the store or one of its parents is owned by another user or is writable by
   group or others.
3. **The store location cannot be chosen.** There is no flag or environment variable for it, so
   `sudo hostundo snap` cannot be turned into "write a root-owned file anywhere".
4. **No shell is ever used.** Every command runs as an argument list with a fixed system `PATH`, and
   every name taken from a snapshot (unit, container, package, mount point) is checked against a
   strict pattern before it is used.
5. **Restored files cannot be redirected.** A file is restored only to a path inside the directories
   that were recorded, never through a symlinked parent directory, from content whose SHA-256 is
   checked again on read, written to a temporary file and renamed into place.
6. **Secrets never reach a process list.** A re-created container gets its environment through a
   temporary `0600` env file that is removed afterwards, never through `-e KEY=value` arguments.
7. **Nothing runs without being shown first.** `restore` is a dry run unless `-apply` is given, then
   asks for confirmation unless `-yes` is given. Manual steps are never run.

`snap`, `list`, `diff` and `guard` write only inside the store and print no secrets, so they are safe
to allow an agent to run with `sudo` (see the README for a `sudoers` line). `restore -apply` and
`prune` are for humans.

Two consequences of letting an agent run `snap`:

- An agent that snapshots *after* breaking something makes the broken state the newest snapshot.
  hostundo never overwrites a snapshot and only `prune` (not allowed to the agent) deletes one, so
  the good one is still there: pick it by name from `hostundo list` and pass it to `diff` and
  `restore`.
- Each snapshot takes disk space (about 1 MB plus any changed file content), so an agent could fill
  the disk by calling it in a loop. Allow it in `sudoers` only if you accept that.

## Recovering from a failed recovery

- **Checkpoint first.** `restore -apply` saves the current state as an `auto-before-restore`
  snapshot before it changes anything, and changes nothing if that save fails. Restoring to that
  snapshot undoes the restore. These checkpoints never count as "the newest snapshot" and never
  push one you took out of `prune -keep N`.
- **Plans are recomputed, so restores are idempotent.** A plan is always built from the live state
  against the snapshot. If a restore stops half way (Ctrl-C, a crash, a failed step, `-safe-only`),
  running it again plans only what still differs; once nothing differs the plan is empty.
- **One writer at a time.** `snap`, `restore -apply` and `prune` take an exclusive `flock` on the
  store and refuse to start if another one holds it, so a restore never runs against a half-written
  snapshot or a pruned store. `guard` and `diff` only read snapshots, which never change once written.
- **A killed restore is never silent.** Right before the first step, `restore -apply` writes a
  journal (`state/restore-journal`: the target, the checkpoint, and its `-only`/`-skip`/`-safe-only`)
  and deletes it once the run is over. If it is still there, the restore was killed, crashed or cut
  off by a reboot, and every command but `guard` says so, with the command that finishes it (the
  same options) and the one that undoes it. Taking the lock also deletes temporary files only a
  lock holder writes, so a killed restore does not leave a container's secret env file behind.
- **The plan you confirmed is the plan that runs.** After `yes`, the host is read again and the plan
  rebuilt; if it differs from the one shown (someone changed the host meanwhile), nothing runs.
- **Success means the host matches.** After the steps, the host is compared with the snapshot again;
  every remaining difference is listed, and the exit code is 1 unless nothing differs apart from
  what `-only`/`-skip` left out.
- **Nothing is half-saved.** Snapshots and stored files are written to a temporary file and then
  hard-linked into place, so a crash or a full disk leaves either the whole file or none of it. A
  snapshot whose file contents could not all be stored is not saved. Each snapshot carries the
  SHA-256 of its own JSON, checked on every read, so an edit that still parses is caught too. (This
  catches corruption and mistakes, not an attacker: anyone who can rewrite the root-only store can
  also replace the hostundo binary.)

`guard` keeps, per snapshot, the SHA-256 fingerprints of the changes it last saw (in the private
store), and reports only changes that are not among them. Fingerprints are replaced on every run,
so a change that is undone and made again is reported again.

## Known limits

- Linux only, and needs root for a full picture.
- A snapshot is taken section by section over a few seconds, not atomically across subsystems.
- Data is not versioned: a dropped database or a deleted Docker volume is reported, not recovered.
  Use disk snapshots (LVM, btrfs, ZFS, EBS) for that.
- Re-creating a container that was not made by Compose copies the common settings (image, env, ports,
  mounts, network, restart policy, user, entrypoint, command) but not every Docker option, so that step
  is marked review.
- Services are compared by enabled state and by running / failed / stopped, so one-shot units that run
  and exit do not show up as noise.
- Listening ports in the ephemeral range (32768 and up) are ignored.
