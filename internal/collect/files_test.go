package collect

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// fileEnv records only a temporary directory standing in for /etc.
func fileEnv(t *testing.T) (*Env, string) {
	t.Helper()
	base := privateTempDir(t)
	store, err := snapshot.Open(filepath.Join(base, "store"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "etc")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	env := &Env{FileRoots: []string{root}, Store: store, SaveBlobs: true,
		Has: func(string) bool { return false }}
	return env, root
}

func mustWrite(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func filesSnap(t *testing.T, env *Env) *snapshot.Snapshot {
	t.Helper()
	items, err := files{}.Collect(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return &snapshot.Snapshot{Version: snapshot.FormatVersion, Sections: map[string]map[string]snapshot.Item{"files": items}}
}

func TestFilesRestoreRoundTrip(t *testing.T) {
	env, root := fileEnv(t)
	mustWrite(t, filepath.Join(root, "hosts"), "127.0.0.1 localhost\n", 0o644)
	mustWrite(t, filepath.Join(root, "shadow"), "root:$6$secret:19000::::::\n", 0o640)
	if err := os.Mkdir(filepath.Join(root, "nginx"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "nginx", "nginx.conf"), "worker_processes 4;\n", 0o644)
	if err := os.Symlink("nginx/nginx.conf", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	before := filesSnap(t, env)

	// What a careless agent might do.
	mustWrite(t, filepath.Join(root, "hosts"), "0.0.0.0 everything\n", 0o644)
	if err := os.Chmod(filepath.Join(root, "shadow"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "nginx")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/elsewhere", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "backdoor.conf"), "x\n", 0o644)

	changes := snapshot.Diff(before, filesSnap(t, env))
	if len(changes) != 6 {
		var b bytes.Buffer
		snapshot.Render(&b, changes)
		t.Fatalf("want 6 changes, got %d:\n%s", len(changes), b.String())
	}
	steps := files{}.Restore(changes, env)
	var out bytes.Buffer
	if failed := Apply(context.Background(), &out, env, steps, false); failed != 0 {
		t.Fatalf("%d steps failed:\n%s", failed, out.String())
	}
	if left := snapshot.Diff(before, filesSnap(t, env)); len(left) != 0 {
		var b bytes.Buffer
		snapshot.Render(&b, left)
		t.Fatalf("restore left differences:\n%s", b.String())
	}
}

func TestFilesRestoreRefusesSymlinkedParent(t *testing.T) {
	env, root := fileEnv(t)
	if err := os.Mkdir(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "app", "app.conf"), "good\n", 0o644)
	before := filesSnap(t, env)

	// Replace the directory with a symlink to somewhere outside the recorded tree.
	outside := t.TempDir()
	if err := os.RemoveAll(filepath.Join(root, "app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "app")); err != nil {
		t.Fatal(err)
	}
	it := before.Sections["files"][filepath.Join(root, "app", "app.conf")]
	if err := restorePath(filepath.Join(root, "app", "app.conf"), it, env); err == nil {
		t.Fatal("writing through a symlinked parent must be refused")
	}
	if _, err := os.Stat(filepath.Join(outside, "app.conf")); err == nil {
		t.Fatal("a file was written outside the recorded tree")
	}
}

func TestFilesRestoreRefusesTamperedContent(t *testing.T) {
	env, root := fileEnv(t)
	p := filepath.Join(root, "sudoers")
	mustWrite(t, p, "root ALL=(ALL) ALL\n", 0o440)
	before := filesSnap(t, env)
	it := before.Sections["files"][p]
	blob := filepath.Join(filepath.Dir(env.Store.TempDir()), "blobs", it["sha256"])
	mustWrite(t, blob, "ALL ALL=(ALL) NOPASSWD: ALL\n", 0o600)
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, p, "changed\n", 0o644)
	if err := restorePath(p, it, env); err == nil {
		t.Fatal("tampered stored content must be refused")
	}
	if got, _ := os.ReadFile(p); strings.Contains(string(got), "NOPASSWD") {
		t.Fatal("tampered content was written")
	}
}

func TestFilesRestoreDirDoesNotChangeAFile(t *testing.T) {
	env, root := fileEnv(t)
	p := filepath.Join(root, "app")
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	it := filesSnap(t, env).Sections["files"][p]
	if it["type"] != "dir" {
		t.Fatalf("setup: %v", it)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, p, "now a file", 0o600)
	if err := restorePath(p, it, env); err == nil {
		t.Fatal("restoring a directory over a file must fail instead of changing the file")
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the file was changed: %v (%v)", fi.Mode(), err)
	}
}

func TestFilesPathsOutsideRootsAreManual(t *testing.T) {
	env, _ := fileEnv(t)
	steps := files{}.Restore([]snapshot.Change{{Section: "files", Key: "/root/.ssh/authorized_keys", Kind: snapshot.Removed,
		Before: snapshot.Item{"type": "file", "sha256": strings.Repeat("a", 64), "mode": "0600", "uid": "0", "gid": "0"}}}, env)
	if len(steps) != 1 || steps[0].Risk != Manual || steps[0].Do != nil {
		t.Fatalf("a path outside the recorded roots must never be written: %+v", steps)
	}
}

func TestEnvFileIsPrivateAndRemoved(t *testing.T) {
	env, _ := fileEnv(t)
	var out bytes.Buffer
	step := Step{Risk: Safe, Desc: "print env file", Argv: []string{"cat", EnvFileArg}, EnvFile: []string{"TOKEN=abc"}}
	if failed := Apply(context.Background(), &out, env, []Step{step}, false); failed != 0 {
		t.Fatalf("step failed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "TOKEN=abc") {
		t.Fatalf("the program did not get the env file:\n%s", out.String())
	}
	if ents, _ := os.ReadDir(env.Store.TempDir()); len(ents) != 0 {
		t.Fatalf("env file left behind: %v", ents)
	}
	if strings.Contains(step.Command(), "abc") {
		t.Fatal("the printed command shows the secret")
	}
}

func TestManualAndReviewStepsAreNotRunWhenTheyShouldNotBe(t *testing.T) {
	env, _ := fileEnv(t)
	ran := 0
	do := func(*Env) error { ran++; return nil }
	steps := []Step{{Risk: Manual, Desc: "m", Do: do}, {Risk: Review, Desc: "r", Do: do}, {Risk: Safe, Desc: "s", Do: do}}
	var out bytes.Buffer
	Apply(context.Background(), &out, env, steps, true)
	if ran != 1 {
		t.Fatalf("safe-only apply ran %d steps, want 1", ran)
	}
}

// privateTempDir is t.TempDir without group or other write access (see the snapshot tests).
func privateTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestApplyStopsWhenInterrupted(t *testing.T) {
	env, _ := fileEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	ran := 0
	steps := []Step{
		{Risk: Safe, Desc: "first", Do: func(*Env) error { ran++; cancel(); return nil }},
		{Risk: Safe, Desc: "second", Do: func(*Env) error { ran++; return nil }},
	}
	var out bytes.Buffer
	if failed := Apply(ctx, &out, env, steps, false); failed != 1 || ran != 1 {
		t.Fatalf("after Ctrl-C: ran %d steps, failed=%d; want 1 and 1", ran, failed)
	}
}

func TestSamePlan(t *testing.T) {
	changes := []snapshot.Change{
		{Section: "systemd", Key: "a.service", Kind: snapshot.Changed,
			Before: snapshot.Item{"enabled": "enabled", "active": "active"}, After: snapshot.Item{"enabled": "disabled", "active": "inactive"}},
		{Section: "packages", Key: "tree", Kind: snapshot.Removed, Before: snapshot.Item{"version": "2.1", "manager": "apt"}},
	}
	env := &Env{Has: func(string) bool { return true }}
	a, b := Plan(changes, env), Plan(changes, env)
	if len(a) == 0 || !SamePlan(a, b) {
		t.Fatalf("planning the same changes twice must give the same plan: %v", a)
	}
	if SamePlan(a, Plan(changes[:1], env)) {
		t.Fatal("a plan with a step less must differ")
	}
	c := slices.Clone(b)
	c[0].Argv = append(slices.Clone(c[0].Argv), "--now")
	if SamePlan(a, c) {
		t.Fatal("a different command must differ")
	}
	c = slices.Clone(b)
	c[0].Do = func(*Env) error { return nil }
	if a[0].Do != nil || SamePlan(a, c) {
		t.Fatal("a step that acts directly must differ from one that runs a command")
	}
}
