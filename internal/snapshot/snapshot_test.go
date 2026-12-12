package snapshot

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(privateTempDir(t), "store"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenRefusesStoreOthersCanRead(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "store")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("a 0755 store must be refused")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err != nil {
		t.Fatalf("a 0700 store must be accepted: %v", err)
	}
}

func TestOpenRefusesSymlinkedStore(t *testing.T) {
	base := privateTempDir(t)
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "store")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(link); err == nil {
		t.Fatal("a symlinked store must be refused")
	}
}

func TestOpenRefusesWorldWritableParent(t *testing.T) {
	parent := filepath.Join(privateTempDir(t), "open")
	if err := os.Mkdir(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o777); err != nil { // beat the umask
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(parent, "store")); err == nil {
		t.Fatal("a store under a world-writable, non-sticky parent must be refused")
	}
}

func TestSaveLoadAndNeverOverwrite(t *testing.T) {
	s := newStore(t)
	id, err := NewID(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC), "before-agent")
	if err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Version: FormatVersion, ID: id, Host: "h", Sections: map[string]map[string]Item{
		"systemd": {"nginx.service": {"enabled": "enabled", "state": "running"}}}}
	if err := s.Save(snap); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(snap); err == nil {
		t.Fatal("saving the same id twice must fail, never overwrite")
	}
	got, err := s.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Sections["systemd"]["nginx.service"]["state"] != "running" {
		t.Fatalf("round trip lost data: %+v", got)
	}
	fi, err := os.Stat(filepath.Join(s.dir, "snapshots", id+".json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot file must be 0600, got %v (%v)", fi.Mode().Perm(), err)
	}
	if latest, _ := s.Latest(); latest != id {
		t.Fatalf("Latest = %q, want %q", latest, id)
	}
}

func TestIDsCannotEscapeTheStore(t *testing.T) {
	s := newStore(t)
	for _, id := range []string{"../../etc/passwd", "20261212T100000.000Z/../../x", "20261212T100000.000Z-a/b", ""} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true", id)
		}
		if _, err := s.Load(id); err == nil {
			t.Errorf("Load(%q) must fail", id)
		}
	}
	if _, err := NewID(time.Now(), "../evil"); err == nil {
		t.Error("labels with slashes must be refused")
	}
}

func TestTamperedBlobIsRefused(t *testing.T) {
	s := newStore(t)
	h, err := s.PutBlob([]byte("root:x:0:0::/root:/bin/bash\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetBlob(h); err != nil || !bytes.Contains(got, []byte("root:x")) {
		t.Fatalf("GetBlob: %q %v", got, err)
	}
	p := filepath.Join(s.dir, "blobs", h)
	if err := os.WriteFile(p, []byte("evil:x:0:0::/:/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBlob(h); err == nil {
		t.Fatal("content that no longer matches its digest must be refused")
	}
	if _, err := s.GetBlob("../snapshots/x"); err == nil {
		t.Fatal("non-digest blob names must be refused")
	}
}

func snapWith(sections map[string]map[string]Item) *Snapshot {
	return &Snapshot{Version: FormatVersion, Sections: sections}
}

func TestDiff(t *testing.T) {
	before := snapWith(map[string]map[string]Item{
		"systemd": {"a.service": {"state": "running"}, "b.service": {"state": "running"}, "c.service": {"state": "stopped"}},
		"docker":  {"web": {"image": "nginx"}},
	})
	after := snapWith(map[string]map[string]Item{
		"systemd": {"a.service": {"state": "running"}, "b.service": {"state": "stopped"}, "d.service": {"state": "running"}},
	})
	got := map[string]Kind{}
	for _, c := range Diff(before, after) {
		got[c.Section+"/"+c.Key] = c.Kind
	}
	want := map[string]Kind{"systemd/b.service": Changed, "systemd/c.service": Removed,
		"systemd/d.service": Added, "docker/": Unavailable}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
}

func TestOutputNeverShowsSecretsOrControlCharacters(t *testing.T) {
	before := snapWith(map[string]map[string]Item{
		"docker": {"db": {"image": "postgres", "env.DB_PASSWORD": "hunter2-old"}},
		"files":  {"/etc/\x1b[2Jevil": {"type": "file", "sha256": "aa"}},
	})
	after := snapWith(map[string]map[string]Item{
		"docker": {"db": {"image": "postgres", "env.DB_PASSWORD": "hunter2-new"}},
		"files":  {"/etc/\x1b[2Jevil": {"type": "file", "sha256": "bb"}},
	})
	changes := Diff(before, after)
	var text, js bytes.Buffer
	Render(&text, changes)
	if err := RenderJSON(&js, changes); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"text": text.String(), "json": js.String()} {
		if strings.Contains(out, "hunter2") {
			t.Errorf("%s output leaked a secret:\n%s", name, out)
		}
	}
	if strings.Contains(text.String(), "\x1b") {
		t.Errorf("text output contains a raw escape character:\n%q", text.String())
	}
	if !strings.Contains(text.String(), "env.DB_PASSWORD: changed (value hidden)") {
		t.Errorf("text output should say the secret changed:\n%s", text.String())
	}
}

// privateTempDir is t.TempDir without group or other write access: under umask 0002 the test
// framework creates group-writable directories, which the store rightly refuses as parents.
func privateTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestShortenKeepsWholeCharacters(t *testing.T) {
	s := shorten(strings.Repeat("⛔", 100))
	if !utf8.ValidString(s) {
		t.Fatalf("shorten produced invalid UTF-8: %q", s)
	}
}
