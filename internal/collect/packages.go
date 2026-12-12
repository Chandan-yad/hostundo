package collect

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// packages records installed packages and versions from dpkg (Debian, Ubuntu) or rpm (Fedora,
// RHEL, Amazon Linux).
type packages struct{}

func (packages) Name() string { return "packages" }

var (
	pkgNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._-]*(:[a-z0-9]+)?$`)
	pkgVerRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+~:_-]*$`)
)

func (packages) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	switch {
	case env.Has("dpkg-query"):
		out, err := env.Run(ctx, []string{"dpkg-query", "-W", "-f=${db:Status-Abbrev}\t${binary:Package}\t${Version}\n"})
		if err != nil {
			return nil, err
		}
		return parsePackages(string(out), "apt"), nil
	case env.Has("rpm"):
		out, err := env.Run(ctx, []string{"rpm", "-qa", "--qf", "ii \t%{NAME}.%{ARCH}\t%{VERSION}-%{RELEASE}\n"})
		if err != nil {
			return nil, err
		}
		return parsePackages(string(out), "dnf"), nil
	}
	return nil, errors.New("neither dpkg nor rpm found")
}

// parsePackages reads STATUS\tNAME\tVERSION lines and keeps installed packages ("ii", "hi").
func parsePackages(out, manager string) map[string]snapshot.Item {
	items := map[string]snapshot.Item{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || len(f[0]) < 2 || f[0][1] != 'i' || strings.HasSuffix(f[1], ".(none)") {
			continue
		}
		items[f[1]] = snapshot.Item{"version": f[2], "manager": manager}
	}
	return items
}

func (packages) Restore(changes []snapshot.Change, env *Env) []Step {
	var install, remove, manual []string
	manager := "apt"
	for _, c := range changes {
		it := c.Before
		if c.Kind == snapshot.Added {
			it = c.After
		}
		manager = it["manager"]
		if !pkgNameRE.MatchString(c.Key) || (c.Kind != snapshot.Added && !pkgVerRE.MatchString(it["version"])) {
			manual = append(manual, c.Key)
			continue
		}
		switch {
		case c.Kind == snapshot.Added:
			remove = append(remove, c.Key)
		case manager == "dnf":
			name, arch := c.Key, ""
			if i := strings.LastIndex(name, "."); i > 0 {
				name, arch = name[:i], name[i:]
			}
			install = append(install, name+"-"+it["version"]+arch)
		default:
			install = append(install, c.Key+"="+it["version"])
		}
	}
	var steps []Step
	noPrompt := []string{"DEBIAN_FRONTEND=noninteractive"}
	if len(install) > 0 {
		argv := []string{"apt-get", "install", "-y", "--allow-downgrades"}
		if manager == "dnf" {
			argv = []string{"dnf", "install", "-y"}
		}
		steps = append(steps, Step{Section: "packages", Risk: Review, ExtraEnv: noPrompt,
			Desc: "put back removed or changed packages at their recorded versions (the versions must still be downloadable)",
			Argv: append(argv, install...)})
	}
	if len(remove) > 0 {
		argv := []string{"apt-get", "remove", "-y"}
		if manager == "dnf" {
			argv = []string{"dnf", "remove", "-y"}
		}
		steps = append(steps, Step{Section: "packages", Risk: Review, ExtraEnv: noPrompt,
			Desc: "remove packages that were not installed before (check the list: removing can take dependent packages with it)",
			Argv: append(argv, remove...)})
	}
	for _, k := range manual {
		steps = append(steps, Step{Section: "packages", Key: k, Risk: Manual, Desc: "unusual package name or version, left alone: " + k})
	}
	return steps
}
