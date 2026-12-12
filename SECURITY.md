# Security

hostundo runs as root and stores copies of sensitive files, so security bugs matter more here than
in most tools. The guarantees it aims to keep are listed in [docs/design.md](docs/design.md#threat-model).

## Reporting a vulnerability

Please **do not open a public issue**. Report it privately through
[GitHub's private vulnerability reporting](https://github.com/Chandan-yad/hostundo/security/advisories/new).

Include what you did, what happened, and the version (`hostundo version`). You will get a reply
within 7 days. Fixes are released as soon as they are ready, and you are credited unless you ask
not to be.

## In scope

- Any way to make hostundo print a secret value (container environment variables) or file contents.
- Any way to make hostundo write, delete or change a file outside `/etc`, `/var/spool/cron` and
  its own store, or to write through a symlink.
- Any way for a non-root user to read the store, or to make root use a store they control.
- Any way to inject a command or argument through recorded names (units, containers, packages,
  mount points, file names).

## Out of scope

- An attacker who already has root: they can change or delete snapshots (see the threat model).
- Undo steps marked `review` having side effects that the plan describes.
