package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

func TestSelector(t *testing.T) {
	var s selector
	if err := s.Set("nope:x"); err == nil || !strings.Contains(err.Error(), "files") {
		t.Fatalf("an unknown section must be refused and the known ones listed, got %v", err)
	}
	for _, p := range []string{"docker:web", "files:/etc/nginx/", "packages"} {
		if err := s.Set(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		sec, key string
		want     bool
	}{
		{"docker", "web", true},
		{"docker", "web2", false},
		{"files", "/etc/nginx/site.conf", true},
		{"files", "/etc/nginx", true},
		{"files", "/etc/nginxx/a", false},
		{"packages", "tree", true},
		{"systemd", "web", false},
	} {
		if got := s.match(snapshot.Change{Section: tc.sec, Key: tc.key}); got != tc.want {
			t.Errorf("%s:%s: match = %v, want %v", tc.sec, tc.key, got, tc.want)
		}
	}
}

func TestSplitOnlyAndSkip(t *testing.T) {
	changes := []snapshot.Change{{Section: "docker", Key: "a"}, {Section: "docker", Key: "b"}, {Section: "files", Key: "/etc/x"}}
	o := restoreOpts{only: selector{"docker"}, skip: selector{"docker:b"}}
	todo, left := o.split(changes)
	if len(todo) != 1 || todo[0].Key != "a" || len(left) != 2 {
		t.Fatalf("todo %v, left %v", todo, left)
	}
	if todo, left := (restoreOpts{}).split(changes); len(todo) != 3 || len(left) != 0 {
		t.Fatal("without -only or -skip everything is undone")
	}
}

func TestSuggestedCommandKeepsSkip(t *testing.T) {
	o := restoreOpts{safeOnly: true, skip: selector{"files:/etc/my app/", "docker:web"}}
	got := o.command("ID")
	want := "sudo hostundo restore -apply -safe-only -skip 'files:/etc/my app/' -skip docker:web ID"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestUnfinishedRestoreIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := snapshot.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	warnUnfinished(store, &out)
	if out.Len() != 0 {
		t.Fatalf("no journal, no warning: %q", out.String())
	}
	j := `{"target":"20261212T100000.000Z-before-agent","checkpoint":"20261212T110000.000Z-auto-before-restore","started":"2026-12-12T11:00:00Z","skip":["docker:web"]}`
	if err := store.WriteState(journalName, []byte(j)); err != nil {
		t.Fatal(err)
	}
	warnUnfinished(store, &out)
	for _, want := range []string{"did not finish",
		"sudo hostundo restore -apply -skip docker:web 20261212T100000.000Z-before-agent",
		"sudo hostundo restore -apply 20261212T110000.000Z-auto-before-restore"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := store.WriteState(journalName, []byte(`{"target":"../../etc/x"}`)); err != nil {
		t.Fatal(err)
	}
	warnUnfinished(store, &out)
	if !strings.Contains(out.String(), "unreadable") || strings.Contains(out.String(), "etc/x") {
		t.Fatalf("a bad journal must be reported without echoing it: %q", out.String())
	}
}
