# hostundo

**See and undo what an AI agent changed on a Linux server**: its services, containers, mounts,
packages and `/etc`, not just its files. Like `git diff` and `git checkout`, for host state.

[![ci](https://github.com/Chandan-yad/hostundo/actions/workflows/ci.yml/badge.svg)](https://github.com/Chandan-yad/hostundo/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

```
sudo hostundo snap -label before-agent    # 1. record the server
# ... let Claude Code, Codex, Cursor or a teammate work on it ...
sudo hostundo diff                        # 2. see exactly what changed
sudo hostundo restore -apply              # 3. put it back (and keep a checkpoint to undo that too)
```

## Why

Coding agents now run over SSH on real servers. When one goes wrong, the damage is rarely in the
code. In [openai/codex#59060](https://github.com/openai/codex/issues/59060) (546 👍), an agent asked
to *reboot* a server broke its mounts, its systemd units and its containers, and the owner lost more
than $10,000.

Agent checkpoints and tools like [`try`](https://github.com/binpash/try) protect **files**. But
`systemctl` talks to systemd over D-Bus, `docker` talks to the Docker daemon over a socket, and
`mount` changes kernel state. None of that is a file the agent edited, so a file-level undo never
sees it. The tools that do cover a whole system roll back everything at once:

| | Agent checkpoints, `try` | etckeeper | Timeshift, Snapper | hostundo |
|---|---|---|---|---|
| Config files in `/etc` | `try`: yes | yes | yes | yes |
| A stopped, disabled or masked service | no | unit files only | only by rolling the whole disk back and rebooting | yes, in place |
| A removed or stopped container | no | no | same | yes, in place |
| An unmounted disk | no | no | no | yes |
| Installed, removed or downgraded packages | partly | records the list | whole disk | yes, package by package |
| Keeps the good changes made since | yes | yes | no | yes: every step is shown first |
| Tells the agent right after it breaks something | no | no | no | yes ([`guard`](#use-it-with-an-ai-agent)) |
| Needs | nothing | git | btrfs, or a reboot to restore | nothing |

## What it looks like

This is real output from the [end-to-end test](scripts/integration-test.sh), which CI runs on every
change on a real Ubuntu machine and on Debian 13, Fedora 45 and Rocky Linux 10 (in
[containers](scripts/distro) with systemd as PID 1), all with systemd and Docker. It sets up a service, a container with a secret in
its environment, a config file, a mounted disk and a package, breaks all five, and restores them.

```
$ sudo hostundo diff
Changes since 20261212T170922.348Z-before-agent:

docker
  - hu-web  (gone, nginx:alpine)

files
  + /etc/hu-demo/agent-leftover.conf  (new, file)
  ~ /etc/hu-demo/app.conf  mode: 0640 -> 0666; content changed
  - /etc/systemd/system/multi-user.target.wants/hu-demo.service  (gone, symlink)

mounts
  - /mnt/hu-data  (gone, /dev/loop0)

ports
  - tcp/0.0.0.0:18080  (gone)
  - tcp6/[::]:18080  (gone)

systemd
  ~ hu-demo.service  enabled: enabled -> disabled; state: running -> stopped

5 removed, 1 added, 2 changed, 0 not comparable
```

```
$ sudo hostundo restore
Undo plan back to 20261212T170922.348Z-before-agent:

  1. [safe] /etc/hu-demo/app.conf: put back the recorded file
  2. [safe] /etc/systemd/system/multi-user.target.wants/hu-demo.service: put back the recorded symlink
  3. [review] /etc/hu-demo/agent-leftover.conf is new: delete it
  4. [safe] reload systemd so restored unit files take effect
       systemctl daemon-reload
  5. [review] /mnt/hu-data is no longer mounted: mount /var/tmp/hu-disk.img there again
       mount -t ext4 -o rw,relatime,loop -- /var/tmp/hu-disk.img /mnt/hu-data
  6. [safe] hu-demo.service was enabled: enable it again
       systemctl enable -- hu-demo.service
  7. [safe] hu-demo.service was running and is now stopped: restart it
       systemctl restart -- hu-demo.service
  8. [review] container hu-web is gone: run it again with its recorded image, env, ports, mounts, network and restart policy (other options such as capabilities or limits are not kept)
       docker run -d --name hu-web --restart unless-stopped --workdir / -p 18080:80/tcp --env-file <private env file: 8 variables, values hidden> --entrypoint /docker-entrypoint.sh nginx:alpine nginx -g 'daemon off;'

5 safe, 3 review, 0 manual (manual steps are never run)
```

After `sudo hostundo restore -apply`, the same test checks that the service is enabled and running,
the container answers on port 18080 with its secret back in its environment, the file has its old
content and mode, the leftover file is gone, the disk is mounted with its data, and `diff` says
`No changes.` The container's secret travels in a private env file, never on the screen, in the
JSON output or in a process list.

## A recovery tool must not need its own recovery tool

Each of these is checked by CI on every change, on Ubuntu and Debian (apt), and Fedora and
Rocky Linux (dnf), not just promised:

| What goes wrong | What hostundo does | Proof |
|---|---|---|
| The disk fills up while taking a snapshot | The snapshot fails with exit 2 and nothing half-written is kept | [end-to-end](scripts/integration-test.sh) |
| A restore stops half way (Ctrl-C, crash, `-safe-only`) | Every run plans from the live state again, so running `restore -apply` again finishes the job | end-to-end |
| A restore is killed (`kill -9`, power loss, reboot) | Every later command warns that it did not finish and prints the exact commands to finish it or undo it; secret files it left behind are deleted | end-to-end (killed mid-restore) |
| The host changes while the plan is on screen | After you type `yes` the host is read again, and if the plan is no longer the same nothing is run | end-to-end |
| Some changes were made on purpose (say, by an admin) | `-skip SECTION[:KEY]` leaves them, `-only` restores just what you name; the suggested commands keep your `-skip` | end-to-end, [unit](main_test.go) |
| A restore leaves something different (a failed, manual or skipped step) | It lists every remaining difference and exits 1, not 0 | end-to-end |
| A restore makes things worse | `restore -apply` first saves the current state as `…-auto-before-restore`; `restore -apply` with that snapshot undoes the restore | end-to-end |
| Two restores (or a restore and a snapshot) run at once | The second one is refused at once and changes nothing | end-to-end, [unit](internal/snapshot/store_more_test.go) |
| You restore twice | The second plan has nothing left to do | end-to-end |
| A stored copy of a file is corrupted or tampered with | Its SHA-256 is checked on every read; the step fails and the bad content is never written | end-to-end, unit |
| A snapshot file is corrupted or edited, even into valid JSON | Its checksum and format are checked on every read, so it is refused, and `prune` deletes nothing rather than guess | unit |
| A file name or container name holds terminal escape codes | They are shown escaped | [fuzzed](internal/snapshot/store_more_test.go) |
| A secret could leak into `diff`, `-json`, `guard` or the plan | It never does, for any input the fuzzer finds | fuzzed, end-to-end |
| `systemctl`, `docker`, `/proc` print something unexpected | The parsers never crash | [fuzzed](internal/collect/fuzz_test.go) |
| A symlink is planted where a file is restored | Restores never follow symlinks or write through a symlinked directory | [unit](internal/collect/files_test.go) |

Not proven yet: Amazon Linux ([#7](https://github.com/Chandan-yad/hostundo/issues/7)); SELinux in
enforcing mode; the distributions' own kernels (the containers run on Ubuntu's kernel in CI); and
hosts with many services that depend on each other.

## Install

Linux only (x86-64 and arm64):

```sh
curl -fsSL https://raw.githubusercontent.com/Chandan-yad/hostundo/main/install.sh | sh
```

[The script](install.sh) installs nothing unless the download matches the release's SHA256SUMS,
and when the GitHub CLI is logged in it also checks that this repository's CI built it. Pin a
version with `HOSTUNDO_VERSION=v0.2.0`. Or do the same by hand:

```sh
curl -fsSLO https://github.com/Chandan-yad/hostundo/releases/latest/download/hostundo-linux-amd64
curl -fsSLO https://github.com/Chandan-yad/hostundo/releases/latest/download/SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
gh attestation verify hostundo-linux-amd64 --repo Chandan-yad/hostundo   # optional: proves CI built it
sudo install -m 0755 hostundo-linux-amd64 /usr/local/bin/hostundo
```

Or build it (Go 1.24 or newer): `go install github.com/Chandan-yad/hostundo@latest`, then copy
`$(go env GOPATH)/bin/hostundo` to `/usr/local/bin/`.

## Use

| Command | What it does |
|---|---|
| `sudo hostundo snap [-label NAME]` | Record the host now. Snapshots are never overwritten. |
| `sudo hostundo list` | List snapshots, oldest first. |
| `sudo hostundo diff [-json] [SNAP [SNAP2]]` | What changed since `SNAP`, or between two snapshots. Exits 0 when nothing changed, 1 when something did, 2 on error. |
| `sudo hostundo restore [SNAP]` | Print the undo plan. Changes nothing. |
| `sudo hostundo restore -apply [-yes] [-safe-only] [SNAP]` | Save the current state as a checkpoint, run the plan after you confirm, then show what still differs. Exits 0 when the host matches `SNAP`, 1 when something still differs or a step failed, 2 when an error stopped it before it changed anything. |
| `… restore … -skip SECTION[:KEY]` / `-only SECTION[:KEY]` | Leave some changes as they are, or undo only some. Repeatable. A `KEY` ending in `/` takes a whole directory: `-skip files:/etc/nginx/`, `-skip docker:web`, `-only packages`. |
| `sudo hostundo guard` | For agent hooks: report changes since the newest snapshot that were not reported before (exit 2), or stay quiet (exit 0). |
| `sudo hostundo prune -keep N [-yes]` | Keep the newest `N` snapshots you took (and the checkpoints after them); delete the rest and the stored files only they needed. |

`SNAP` defaults to the newest snapshot you took; the automatic `auto-before-restore` checkpoints are
skipped.

The first snapshot reads and keeps a copy of every file under `/etc`: a few MB, and 5 to 20 seconds
on a cloud VM whose disk cache is cold (almost all of it is reading). Later snapshots store only
the files that changed and usually take about a second. To measure a bigger host yourself, run
[`scripts/bench-snap.sh`](scripts/bench-snap.sh) on a throwaway VM (it builds tens of thousands of
files in `/etc`, containers and packages, then times `snap` with `/usr/bin/time -v`), or the
per-collector benchmarks in `internal/collect/bench_test.go` with `go test -bench`.

Every undo step is marked **safe** (puts back exactly what was recorded), **review** (usually
right, but can have side effects: read it) or **manual** (hostundo explains, you act). Manual steps
are never run; `-safe-only` skips review steps too.

## Use it with an AI agent

**Any agent:** run `sudo hostundo snap -label before-agent` before you hand it the server, and
`sudo hostundo diff` when it is done.

**Claude Code:** snapshot when a session starts, check the host after **every** shell command the
agent runs, and keep a report when it ends, with [hooks](https://code.claude.com/docs/en/hooks) in
`~/.claude/settings.json`:

```json
{
  "hooks": {
    "SessionStart": [{ "matcher": "startup", "hooks": [{ "type": "command",
      "command": "sudo -n /usr/local/bin/hostundo snap -label claude-session" }] }],
    "PostToolUse": [{ "matcher": "Bash", "hooks": [{ "type": "command",
      "command": "sudo -n /usr/local/bin/hostundo guard" }] }],
    "SessionEnd": [{ "hooks": [{ "type": "command",
      "command": "sudo -n /usr/local/bin/hostundo diff > ~/hostundo-last-session.txt; true" }] }]
  }
}
```

`guard` is what makes this more than a backup. When a command stops a service, removes a container
or unmounts a disk, Claude Code shows the agent this report right away (a hook that exits 2 sends
its output to the agent), so it can notice and fix the damage before it builds on it, as the agent
in codex#59060 did for hours. Real output from the end-to-end test, right after
`systemctl disable --now hu-demo.service`:

```
hostundo: the host changed (compared with snapshot 20261212T175527.268Z-before-agent):

files
  - /etc/systemd/system/multi-user.target.wants/hu-demo.service  (gone, symlink)

systemd
  ~ hu-demo.service  enabled: enabled -> disabled; state: running -> stopped

1 removed, 0 added, 1 changed, 0 not comparable
Check that this was intended. To undo everything since that snapshot: sudo hostundo restore 20261212T175527.268Z-before-agent
```

Each change is reported once; a change that is undone and made again is reported again. `guard`
adds about a second to each command (it reads `/etc` and asks systemd and Docker).

`sudo -n` needs a rule that lets your user run only these commands without a password. Create it
with `sudo visudo -f /etc/sudoers.d/hostundo` (replace `alice`):

```
alice ALL=(root) NOPASSWD: /usr/local/bin/hostundo snap, /usr/local/bin/hostundo snap *, /usr/local/bin/hostundo diff, /usr/local/bin/hostundo diff *, /usr/local/bin/hostundo list, /usr/local/bin/hostundo guard
```

`snap`, `diff`, `list` and `guard` only write inside hostundo's own store and never print secrets,
so this is safe to give an agent. hostundo rejects any extra argument, so `snap *` cannot be
stretched into `restore`. Keep `restore -apply` and `prune` for humans.

## What it records

| Section | From | Undo |
|---|---|---|
| `files` | everything under `/etc` and `/var/spool/cron`: type, owner, mode, SHA-256, and the content of files up to 4 MiB | write the content back, fix owner and mode, delete new files |
| `mounts` | real filesystems in `/proc/self/mountinfo` (plus the image file behind loop devices) | `mount` / `umount` |
| `packages` | `dpkg-query` or `rpm` | `apt-get` / `dnf` install, downgrade or remove |
| `sysctl` | allowlisted kernel tunables under `/proc/sys` | restore the recorded value of a changed allowlisted key |
| `systemd` | services, sockets and timers: enabled state and running / failed / stopped | `enable`, `disable`, `mask`, `unmask`, `restart`, `stop` |
| `docker` | every container's image, state, env, ports, mounts, network, restart policy, user, entrypoint, command, Compose project | `start`, `unpause`, `docker compose up`, or `docker run` |
| `docker-volumes` | named volumes | none: lost data is reported, never faked |
| `ports` | listening TCP ports below 32768 | none: it is a symptom; the cause is in another section |

## Security

hostundo runs as root and keeps copies of files like `/etc/shadow`, so it is built to be boring:

- **No secret in any output.** Container environment values and file contents are never printed,
  so showing `diff` or `guard` to an agent is safe. Terminal control characters in names are
  escaped. Both are fuzzed in CI.
- **A private store at a fixed place.** `/var/lib/hostundo` is `0700`, files are `0600`, and
  hostundo refuses a store (or a parent directory) that another user owns or can write. There is no
  option to move it. Old copies of secrets leave the store with `prune`.
- **No shell, ever.** Commands are argument lists, found only in system directories, and every
  name taken from the host is checked against a strict pattern first.
- **Files are restored only inside `/etc` and `/var/spool/cron`**, never through a symlinked
  directory, from content whose SHA-256 is checked again, written to a temporary file and renamed
  into place.
- **Standard library only.** No third-party Go modules. Releases are built by CI with signed build
  provenance.

Why the store is not encrypted: the key would have to live on the same machine, readable by the
same root user who can already read the store, so it would protect nothing.

The full threat model, including what hostundo does **not** protect against, is in
[docs/design.md](docs/design.md#threat-model). Report vulnerabilities privately: see
[SECURITY.md](SECURITY.md).

## Limits

- **It sees what changed, not who changed it.** hostundo compares two moments, so anything that
  changed in between shows up, whether an agent, an administrator or a package update did it. To
  narrow it down: take the snapshot right before the agent starts (the `SessionStart` hook above);
  run `guard` after every agent command, so each change is reported right after the command that
  most likely made it; and `-skip` what you know was done on purpose.
- **Restore order is fixed, not a dependency graph.** Files go first (unit files, fstab, configs),
  then mounts, packages, services and containers, because each of those usually needs the ones
  before it. Dependencies inside a section (a service that needs another service) are not worked
  out; the plan shows the order before anything runs.
- Data is not versioned: a dropped database or a deleted volume is reported, not brought back. Use
  disk snapshots (LVM, btrfs, ZFS, EBS) for data.
- A snapshot is taken section by section over a few seconds, not in one instant. Take it when
  nothing else is changing the host.
- An agent with root can delete hostundo's snapshots too. hostundo guards against mistakes, not
  against an attacker.
- Re-creating a container that Compose did not make keeps the common settings, not every Docker
  option, so that step is marked review.
- Package downgrades need the old version to still be in your package mirrors.

## Contributing

New contributors are very welcome. Each kind of state is one file in
[`internal/collect`](internal/collect), and firewall rules, Podman, Kubernetes objects, `sysctl`,
routes and kernel modules are all waiting for someone. You can run the whole end-to-end test with
only Docker, on Linux or macOS.

Start with a [good first issue](https://github.com/Chandan-yad/hostundo/issues?q=is%3Aissue%20state%3Aopen%20label%3A%22good%20first%20issue%22)
and [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache-2.0](LICENSE)
