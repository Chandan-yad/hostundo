# hostundo

**`git diff` and undo for a whole Linux server**, for the day an AI agent (or you) breaks it.

[![ci](https://github.com/Chandan-yad/hostundo/actions/workflows/ci.yml/badge.svg)](https://github.com/Chandan-yad/hostundo/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

```
sudo hostundo snap -label before-agent    # 1. record the server
# ... let Claude Code, Codex, Cursor or a teammate work on it ...
sudo hostundo diff                        # 2. see exactly what changed
sudo hostundo restore -apply              # 3. put it back
```

## Why

Coding agents now run over SSH on real servers. When one goes wrong, the damage is rarely in the
code. In [openai/codex#59060](https://github.com/openai/codex/issues/59060) (546 👍), an agent asked
to *reboot* a server broke its mounts, its systemd units and its containers, and the owner lost more
than $10,000.

Agent checkpoints and tools like [`try`](https://github.com/binpash/try) protect **files**. But
`systemctl` talks to systemd over D-Bus, `docker` talks to the Docker daemon over a socket, and
`mount` changes kernel state. None of that is a file the agent edited, so a file-level undo never
sees it.

| What broke | Agent checkpoints | `try` | hostundo |
|---|---|---|---|
| A config file in `/etc` | only in the project folder | yes | yes |
| A service stopped, disabled or masked | no | no | yes |
| A container removed or stopped | no | no | yes |
| A disk unmounted | no | no | yes |
| Packages installed, removed or downgraded | no | partly | yes |
| A port no longer listening | no | no | yes (shown) |

## What it looks like

This is real output from the [integration test](scripts/integration-test.sh), which CI runs on
every change on a real Ubuntu machine with systemd and Docker. It sets up a service, a container
with a secret in its environment, a config file and a mounted disk, breaks all four, and restores
them.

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
`No changes.`

The container's secret is in the plan's env file, never on the screen, in the JSON output or in a
process list.

## Install

Linux only (x86-64 and arm64). Download a release and check it before running it as root:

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
| `sudo hostundo snap [-label NAME]` | Record the host now. Snapshots are never overwritten or deleted. |
| `sudo hostundo list` | List snapshots, oldest first. |
| `sudo hostundo diff [-json] [SNAP [SNAP2]]` | What changed since `SNAP` (default: newest), or between two snapshots. Exits 0 when nothing changed, 1 when something did, 2 on error. |
| `sudo hostundo restore [SNAP]` | Print the undo plan. Changes nothing. |
| `sudo hostundo restore -apply [-yes] [-safe-only] [SNAP]` | Run the plan after you confirm, then show what still differs. |

The first snapshot reads and keeps a copy of every file under `/etc`: a few MB, and 5 to 20 seconds
on a cloud VM whose disk cache is cold (almost all of it is reading). Later snapshots store only
the files that changed and usually take about a second.

Every undo step is marked **safe** (puts back exactly what was recorded), **review** (usually
right, but can have side effects: read it) or **manual** (hostundo explains, you act). Manual steps
are never run; `-safe-only` skips review steps too.

## Use it with an AI agent

**Any agent:** run `sudo hostundo snap -label before-agent` before you hand it the server, and
`sudo hostundo diff` when it is done.

**Claude Code:** snapshot at the start of every session and keep a report at the end, with
[hooks](https://code.claude.com/docs/en/hooks) in `~/.claude/settings.json`:

```json
{
  "hooks": {
    "SessionStart": [{ "matcher": "startup", "hooks": [{ "type": "command",
      "command": "sudo -n /usr/local/bin/hostundo snap -label claude-session" }] }],
    "SessionEnd": [{ "hooks": [{ "type": "command",
      "command": "sudo -n /usr/local/bin/hostundo diff > ~/hostundo-last-session.txt; true" }] }]
  }
}
```

`sudo -n` needs a rule that lets your user run only the read-and-record commands without a
password. Create it with `sudo visudo -f /etc/sudoers.d/hostundo` (replace `alice`):

```
alice ALL=(root) NOPASSWD: /usr/local/bin/hostundo snap, /usr/local/bin/hostundo snap *, /usr/local/bin/hostundo diff, /usr/local/bin/hostundo diff *, /usr/local/bin/hostundo list
```

`snap`, `diff` and `list` only write inside hostundo's own store and never print secrets, so this is
safe to give an agent. hostundo rejects any extra argument, so `snap *` cannot be stretched into
`restore`. Keep `restore -apply` for humans.

## What it records

| Section | From | Undo |
|---|---|---|
| `files` | everything under `/etc` and `/var/spool/cron`: type, owner, mode, SHA-256, and the content of files up to 4 MiB | write the content back, fix owner and mode, delete new files |
| `mounts` | real filesystems in `/proc/self/mountinfo` (plus the image file behind loop devices) | `mount` / `umount` |
| `packages` | `dpkg-query` or `rpm` | `apt-get` / `dnf` install, downgrade or remove |
| `systemd` | services, sockets and timers: enabled state and running / failed / stopped | `enable`, `disable`, `mask`, `unmask`, `restart`, `stop` |
| `docker` | every container's image, state, env, ports, mounts, network, restart policy, user, entrypoint, command, Compose project | `start`, `unpause`, `docker compose up`, or `docker run` |
| `docker-volumes` | named volumes | none: lost data is reported, never faked |
| `ports` | listening TCP ports below 32768 | none: it is a symptom; the cause is in another section |

## Security

hostundo runs as root and keeps copies of files like `/etc/shadow`, so it is built to be boring:

- **No secret in any output.** Container environment values and file contents are never printed,
  so showing `diff` to an agent is safe. Terminal control characters in names are escaped.
- **A private store at a fixed place.** `/var/lib/hostundo` is `0700`, files are `0600`, and
  hostundo refuses a store (or a parent directory) that another user owns or can write. There is no
  option to move it.
- **No shell, ever.** Commands are argument lists, found only in system directories, and every
  name taken from the host is checked against a strict pattern first.
- **Files are restored only inside `/etc` and `/var/spool/cron`**, never through a symlinked
  directory, from content whose SHA-256 is checked again, written to a temporary file and renamed
  into place.
- **Standard library only.** No third-party Go modules. Releases are built by CI with signed build
  provenance.

The full threat model, including what hostundo does **not** protect against, is in
[docs/design.md](docs/design.md#threat-model). Report vulnerabilities privately: see
[SECURITY.md](SECURITY.md).

## Limits

- Data is not versioned: a dropped database or a deleted volume is reported, not brought back. Use
  disk snapshots (LVM, btrfs, ZFS, EBS) for data.
- An agent with root can delete hostundo's snapshots too. hostundo guards against mistakes, not
  against an attacker.
- Re-creating a container that Compose did not make keeps the common settings, not every Docker
  option, so that step is marked review.
- Package downgrades need the old version to still be in your package mirrors.

## Contributing

Each kind of state is one file in [`internal/collect`](internal/collect). Firewall rules, Podman,
Kubernetes objects, `sysctl`, routes and user crontabs are all waiting for someone. Start with
[CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache-2.0](LICENSE)
