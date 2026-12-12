# Contributing

Thanks for helping. hostundo is small on purpose: Go standard library only, one file per kind of
host state.

## Pick something to work on

Issues labelled [good first issue](https://github.com/Chandan-yad/hostundo/issues?q=is%3Aissue%20state%3Aopen%20label%3A%22good%20first%20issue%22)
are small and explain what to change. Comment on one to say you're taking it and I'll assign it to
you. If there's no update for two weeks I may give it to someone else, but just say if you need
more time.

Want to do something that has no issue yet? Open one and ask first, so you don't spend a weekend on
something I can't merge. For questions, or an idea you want to talk through, use
[Discussions](https://github.com/Chandan-yad/hostundo/discussions).

GitHub holds the CI of a first pull request until I approve it, so don't worry if the checks don't
start right away. Opening a draft pull request early is fine if you want feedback.

Code isn't the only way to help: running the tests on your distribution, fixing the docs and
writing a clear bug report all count.

## Get started

```sh
git clone https://github.com/Chandan-yad/hostundo && cd hostundo
go test ./...          # unit tests run on Linux and macOS, no root needed
go vet ./...
```

The end-to-end test breaks and restores a real service, container, file and mount, so run it only
on a throwaway Linux VM with systemd and Docker (CI runs it on every pull request):

```sh
go build -o hostundo . && sudo scripts/integration-test.sh ./hostundo
```

Or, with only Docker (on Linux or macOS), run it in a throwaway container of any distribution in
[scripts/distro](scripts/distro), with systemd and Docker inside:

```sh
GOOS=linux CGO_ENABLED=0 go build -o hostundo . && scripts/distro/run-integration.sh debian ./hostundo
```

## Add a Linux distribution

Add a folder under `scripts/distro` with a `Dockerfile` that installs systemd, Docker, e2fsprogs,
util-linux, procps, iproute and curl and boots systemd, pin its base image by digest, run it with
the command above, and add its name to the `matrix` in `.github/workflows/ci.yml`. Copy the
closest existing one: `debian` (apt), `fedora` or `rocky` (dnf).

## Add a new kind of state (the best first contribution)

Each collector is one file in `internal/collect` implementing:

```go
type Collector interface {
	Name() string
	Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error)
	Restore(changes []snapshot.Change, env *Env) []Step
}
```

1. **Collect** returns the live state as `key -> fields`. Pick a stable key (a name, not an ID that
   changes on every restart) and only fields that matter, so the diff has no noise. Put the parsing
   in a separate function that takes plain text, so it can be tested with a fixture.
2. **Restore** turns changes back into steps. Mark each step `Safe` (puts back exactly what was
   recorded), `Review` (can have side effects) or `Manual` (explain only).
3. Add it to `All` in `collect.go`, in restore order.
4. Add a test with real command output as a fixture.

Ideas waiting for someone: firewall rules (`nft`, `iptables`, `ufw`), Podman containers, k3s and
Kubernetes objects, `sysctl` values, network interfaces and routes, kernel modules, snap and flatpak
packages. Look for issues labelled `good first issue`.

## Rules for every change

These keep the [security guarantees](docs/design.md#threat-model) true:

- **Never print a secret.** Store secret values under a field starting with `env.`; every output
  path hides those. Never print file contents.
- **Never use a shell.** Build commands as argument lists. Check every name that came from the host
  against a strict pattern before it goes into a command, and put `--` before it when the program
  supports it.
- **Never follow a symlink when writing**, and never write outside `FileRoots`.
- **No new dependencies** without a very good reason: hostundo runs as root.
- Tests for new parsing and for every new kind of undo step.

## Pull requests

Keep them focused, run `gofmt`, `go vet` and `go test`, and say in the description how you tested
it. By contributing you agree that your work is licensed under the Apache License 2.0.
