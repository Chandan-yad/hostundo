// Package collect records host state (one collector per kind of state) and turns changes back
// into undo steps.
package collect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// Collector records one kind of host state and knows how to put it back.
//
// To support a new kind of state, add one file with a type that implements this interface and
// add it to All. See CONTRIBUTING.md.
type Collector interface {
	// Name is the section name in snapshots, such as "systemd".
	Name() string
	// Collect returns the live state, keyed by a stable name. An error means "not available on
	// this host" and leaves the section out of the snapshot.
	Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error)
	// Restore returns the steps that turn the changed items back into their recorded state, in
	// the order they must run.
	Restore(changes []snapshot.Change, env *Env) []Step
}

// All lists the collectors in restore order: files first (unit files, fstab), then mounts,
// packages, services, and containers last.
var All = []Collector{files{}, sysctl{},
		mounts{}, packages{}, systemd{}, docker{}, dockerVolumes{}, ports{}}

// FileRoots are the only directories whose files are recorded, and the only places restore will
// ever write a file.
var FileRoots = []string{"/etc", "/var/spool/cron"}

// safePath is the only PATH used to find and run programs. A caller's PATH is never trusted:
// under "sudo -E" it could point at a fake systemctl.
var safePath = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

const cmdTimeout = 2 * time.Minute

// Env is everything collectors touch on the host, so tests can replace it.
type Env struct {
	Run       func(ctx context.Context, argv []string) ([]byte, error)
	Has       func(prog string) bool
	Proc      string   // procfs mount, normally /proc
	Sys       string   // sysfs mount, normally /sys
	FileRoots []string // directories recorded by the files collector
	Store     *snapshot.Store
	SaveBlobs bool  // store file contents (true for snap, false when only comparing)
	StoreErr  error // first failure to store a file's content: the snapshot must then not be saved
}

// HostEnv returns an Env for the real host.
func HostEnv(store *snapshot.Store, saveBlobs bool) *Env {
	return &Env{
		Run: func(ctx context.Context, argv []string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
			defer cancel()
			cmd, err := command(ctx, argv, nil)
			if err != nil {
				return nil, err
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("%s: %w: %s", argv[0], err, bytes.TrimSpace(stderr.Bytes()))
			}
			return out, nil
		},
		Has:       func(prog string) bool { _, err := lookPath(prog); return err == nil },
		Proc:      "/proc",
		Sys:       "/sys",
		FileRoots: FileRoots,
		Store:     store,
		SaveBlobs: saveBlobs,
	}
}

func lookPath(prog string) (string, error) {
	for _, dir := range safePath {
		p := filepath.Join(dir, prog)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found in %v", prog, safePath)
}

// command builds an exec.Cmd from an argument list: no shell, fixed PATH, C locale.
func command(ctx context.Context, argv, extraEnv []string) (*exec.Cmd, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	p, err := lookPath(argv[0])
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, p, argv[1:]...)
	cmd.Env = append([]string{"PATH=" + joinPath(), "LC_ALL=C", "HOME=/root"}, extraEnv...)
	return cmd, nil
}

func joinPath() string {
	s := safePath[0]
	for _, d := range safePath[1:] {
		s += ":" + d
	}
	return s
}

// Take records the live state of the host.
func Take(ctx context.Context, env *Env, id, label string) *snapshot.Snapshot {
	host, _ := os.Hostname()
	snap := &snapshot.Snapshot{
		Version: snapshot.FormatVersion, ID: id, Label: label, Host: host,
		Created: time.Now().UTC(), FileRoots: env.FileRoots,
		Sections: map[string]map[string]snapshot.Item{},
	}
	for _, c := range All {
		items, err := c.Collect(ctx, env)
		if err != nil {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("%s: %v", c.Name(), err))
			continue
		}
		snap.Sections[c.Name()] = items
	}
	return snap
}

// Plan turns changes into undo steps, collector by collector in restore order.
func Plan(changes []snapshot.Change, env *Env) []Step {
	bySection := map[string][]snapshot.Change{}
	for _, c := range changes {
		if c.Kind == snapshot.Unavailable {
			continue
		}
		bySection[c.Section] = append(bySection[c.Section], c)
	}
	var steps []Step
	for _, c := range changes {
		if c.Kind == snapshot.Unavailable {
			steps = append(steps, Step{Section: c.Section, Risk: Manual,
				Desc: c.Section + " could not be compared (not collected in both states); check it by hand"})
		}
	}
	for _, col := range All {
		got := col.Restore(bySection[col.Name()], env)
		steps = append(steps, got...)
		// Restored unit files only take effect after a reload.
		if col.Name() == "files" && len(got) > 0 && env.Has("systemctl") {
			steps = append(steps, Step{Section: "systemd", Risk: Safe,
				Desc: "reload systemd so restored unit files take effect",
				Argv: []string{"systemctl", "daemon-reload"}})
		}
	}
	return steps
}
