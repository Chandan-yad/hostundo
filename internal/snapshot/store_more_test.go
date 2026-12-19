package snapshot

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
)

func saveAt(t *testing.T, s *Store, minute int, label string, files map[string]Item) string {
	t.Helper()
	id, err := NewID(time.Date(2026, 12, 12, 10, minute, 0, 0, time.UTC), label)
	if err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Version: FormatVersion, ID: id, Host: "h", Sections: map[string]map[string]Item{"files": files}}
	if err := s.Save(snap); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCheckFreeSpace(t *testing.T) {
	for _, free := range []uint64{0, 1, 50 << 20, MinFreeSpace - 1} {
		err := checkFreeSpace(free)
		if err == nil {
			t.Errorf("checkFreeSpace(%d) = nil, want refusal below %d bytes", free, MinFreeSpace)
			continue
		}
		for _, want := range []string{"prune -keep", "100 MB"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("checkFreeSpace(%d) = %q, want it to mention %q", free, err, want)
			}
		}
	}
	if err := checkFreeSpace(50 << 20); err == nil || !strings.Contains(err.Error(), "50 MB") {
		t.Fatalf("the refusal should say how much is free, got %v", err)
	}
	for _, free := range []uint64{MinFreeSpace, MinFreeSpace + 1, 1 << 30} {
		if err := checkFreeSpace(free); err != nil {
			t.Errorf("checkFreeSpace(%d) = %v, want nil at or above the minimum", free, err)
		}
	}
	if _, err := newStore(t).FreeSpace(); err != nil {
		t.Fatalf("FreeSpace on a real store: %v", err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	s := newStore(t)
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(); err == nil || !strings.Contains(err.Error(), "another hostundo") {
		t.Fatalf("a second writer must be refused, got %v", err)
	}
	unlock()
	unlock2, err := s.Lock()
	if err != nil {
		t.Fatalf("lock must be free again after unlock: %v", err)
	}
	unlock2()
}

func TestLatestSkipsAutomaticSnapshots(t *testing.T) {
	s := newStore(t)
	if _, err := s.Latest(); err == nil {
		t.Fatal("empty store must have no latest snapshot")
	}
	auto := saveAt(t, s, 1, AutoPrefix+"before-restore", nil)
	if _, err := s.Latest(); err == nil {
		t.Fatal("an automatic snapshot alone must not count as the newest one")
	}
	user := saveAt(t, s, 2, "before-agent", nil)
	saveAt(t, s, 3, AutoPrefix+"before-restore", nil)
	if got, _ := s.Latest(); got != user {
		t.Fatalf("Latest = %s, want %s (newer automatic ones are skipped)", got, user)
	}
	if !IsAuto(auto) || IsAuto(user) {
		t.Fatal("IsAuto is wrong")
	}
}

func TestPruneKeepsWhatRemainingSnapshotsNeed(t *testing.T) {
	s := newStore(t)
	put := func(c string) string {
		h, err := s.PutBlob([]byte(c))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	onlyOld, shared, onlyNew, orphan := put("old"), put("shared"), put("new"), put("orphan")
	old := saveAt(t, s, 1, "a", map[string]Item{"/etc/a": {"sha256": onlyOld}, "/etc/s": {"sha256": shared}})
	mid := saveAt(t, s, 2, "b", map[string]Item{"/etc/s": {"sha256": shared}})
	saveAt(t, s, 3, "c", map[string]Item{"/etc/s": {"sha256": shared}, "/etc/n": {"sha256": onlyNew}})

	ids, _ := s.List()
	drop := PruneSet(ids, 2)
	if len(drop) != 1 || drop[0] != old {
		t.Fatalf("PruneSet = %v, want [%s]", drop, old)
	}
	n, err := s.Prune(drop)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("deleted %d contents, want 2 (the old one and the orphan)", n)
	}
	for _, h := range []string{shared, onlyNew} {
		if _, err := s.GetBlob(h); err != nil {
			t.Fatalf("content a remaining snapshot needs was deleted: %v", err)
		}
	}
	for _, h := range []string{onlyOld, orphan} {
		if _, err := s.GetBlob(h); err == nil {
			t.Fatal("unneeded content was kept")
		}
	}
	if ids, _ := s.List(); len(ids) != 2 || ids[0] != mid {
		t.Fatalf("snapshots left: %v", ids)
	}
}

func TestPruneSetNeverCountsAutomaticSnapshots(t *testing.T) {
	ids := []string{"20261212T100000.000Z-u1", "20261212T100100.000Z-auto-before-restore",
		"20261212T100200.000Z-u2", "20261212T100300.000Z-auto-before-restore"}
	if got := PruneSet(ids, 1); len(got) != 2 || got[1] != ids[1] {
		t.Fatalf("keep 1 = delete %v, want the first two", got)
	}
	if got := PruneSet(ids, 2); len(got) != 0 {
		t.Fatalf("keep 2 = delete %v, want nothing", got)
	}
	if got := PruneSet(ids[1:2], 1); len(got) != 0 {
		t.Fatalf("with no snapshot you took, delete %v, want nothing", got)
	}
}

func TestPruneDeletesNothingIfAKeptSnapshotIsUnreadable(t *testing.T) {
	s := newStore(t)
	h, _ := s.PutBlob([]byte("x"))
	old := saveAt(t, s, 1, "a", map[string]Item{"/etc/x": {"sha256": h}})
	kept := saveAt(t, s, 2, "b", map[string]Item{"/etc/x": {"sha256": h}})
	if err := os.WriteFile(s.path("snapshots", kept+".json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune([]string{old}); err == nil {
		t.Fatal("prune must refuse when it cannot read a snapshot it keeps")
	}
	if _, err := s.Load(old); err != nil {
		t.Fatalf("a refused prune deleted a snapshot: %v", err)
	}
	if _, err := s.GetBlob(h); err != nil {
		t.Fatalf("a refused prune deleted content: %v", err)
	}
}

func TestStateFiles(t *testing.T) {
	s := newStore(t)
	if got, err := s.ReadState("guard-x"); err != nil || got != nil {
		t.Fatalf("missing state = %q, %v; want nil, nil", got, err)
	}
	for _, v := range []string{"one", "two"} {
		if err := s.WriteState("guard-x", []byte(v)); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ReadState("guard-x"); string(got) != v {
			t.Fatalf("state = %q, want %q", got, v)
		}
	}
	for _, bad := range []string{"..", "../x", ".hidden", "a/b", ""} {
		if err := s.WriteState(bad, nil); err == nil {
			t.Fatalf("state name %q must be refused", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.dir), "x")); err == nil {
		t.Fatal("state escaped the store")
	}
}

func FuzzClean(f *testing.F) {
	for _, s := range []string{"plain", "\x1b[2J\x1b[31mred", "tab\there", "\u202erlo.exe", "nul\x00", "\xff\xfe", `q"\`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, r := range Clean(s) {
			if !unicode.IsGraphic(r) {
				t.Fatalf("Clean(%q) kept non-printable %U", s, r)
			}
		}
	})
}

// FuzzSecretsNeverPrinted feeds arbitrary names and values through both outputs and checks that a
// secret field's value never appears in them, raw, escaped or JSON-encoded.
func FuzzSecretsNeverPrinted(f *testing.F) {
	f.Add("docker", "db", "env.DB_PASSWORD", "hunter2-old", "hunter2-new", "postgres:16")
	f.Add("x", "k\x1b", "env.\n", "\x1b]0;pwned\a", "a\"b\\c", "\u202e")
	f.Fuzz(func(t *testing.T, section, key, field, old, cur, plain string) {
		if !IsSecret(field) || len(old) < 6 || len(cur) < 6 {
			return
		}
		render := func(a, b string) string {
			before := &Snapshot{Sections: map[string]map[string]Item{section: {key: {field: a, "image": plain}}}}
			after := &Snapshot{Sections: map[string]map[string]Item{section: {key: {field: b, "image": plain + "2"}}}}
			var out bytes.Buffer
			changes := Diff(before, after)
			Render(&out, changes)
			if err := RenderJSON(&out, changes); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		baseline := render("\x00placeholder-a", "\x00placeholder-b")
		out := render(old, cur)
		for _, secret := range []string{old, cur} {
			j, _ := json.Marshal(secret)
			for _, form := range []string{secret, Clean(secret), string(j[1 : len(j)-1])} {
				if len(form) >= 6 && !strings.Contains(baseline, form) && strings.Contains(out, form) {
					t.Fatalf("secret %q printed as %q", secret, form)
				}
			}
		}
	})
}

func TestSnapshotChecksumCatchesEditsThatStillParse(t *testing.T) {
	s := newStore(t)
	id, err := NewID(time.Now(), "x")
	if err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Version: FormatVersion, ID: id, Host: "h", Created: time.Now().UTC(),
		Sections: map[string]map[string]Item{"files": {"/etc/a": {"mode": "640"}}}}
	if err := s.Save(snap); err != nil {
		t.Fatal(err)
	}
	if snap.Checksum != "" {
		t.Fatal("Save must not change the caller's snapshot")
	}
	got, err := s.Load(snap.ID)
	if err != nil || got.Checksum == "" || got.Sections["files"]["/etc/a"]["mode"] != "640" {
		t.Fatalf("round trip: %v %+v", err, got)
	}

	p := s.path("snapshots", snap.ID+".json")
	data, _ := os.ReadFile(p)
	if err := os.WriteFile(p, bytes.Replace(data, []byte(`"640"`), []byte(`"777"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(snap.ID); err == nil || !strings.Contains(err.Error(), "tampered") {
		t.Fatalf("an edited snapshot must be refused, got %v", err)
	}

	// Snapshots saved before checksums existed still load.
	old := regexp.MustCompile(`,"checksum":"[0-9a-f]{64}"`).ReplaceAll(data, nil)
	if bytes.Equal(old, data) {
		t.Fatal("test setup: no checksum found")
	}
	if err := os.WriteFile(p, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(snap.ID); err != nil {
		t.Fatalf("a snapshot without a checksum must load: %v", err)
	}
}

func TestRemoveState(t *testing.T) {
	s := newStore(t)
	if err := s.WriteState("restore-journal", []byte("x")); err != nil {
		t.Fatal(err)
	}
	for range 2 { // removing a missing one is fine
		if err := s.RemoveState("restore-journal"); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := s.ReadState("restore-journal"); d != nil || err != nil {
		t.Fatal(d, err)
	}
	if s.RemoveState("../snapshots") == nil {
		t.Fatal("a bad state name must be refused")
	}
}

func TestLockRemovesWhatAKilledRunLeftInTmp(t *testing.T) {
	s := newStore(t)
	for _, n := range []string{"w-1", "env-2", "s-3"} {
		if err := os.WriteFile(filepath.Join(s.TempDir(), n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ents, _ := os.ReadDir(s.TempDir())
	if len(ents) != 1 || ents[0].Name() != "s-3" {
		t.Fatalf("want only s-3 (guard writes it without the lock) left, got %v", ents)
	}
}
