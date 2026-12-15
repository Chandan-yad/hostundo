package collect

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

func TestSysctlCollectAndRestore(t *testing.T) {
	env := &Env{Proc: t.TempDir()}
	path := filepath.Join(env.Proc, "sys", "vm", "swappiness")
	for file, value := range map[string]string{path: "60\n", filepath.Join(env.Proc, "sys", "kernel", "hostname"): "ignored\n"} {
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	c := sysctl{}
	got, err := c.Collect(context.Background(), env)
	if err != nil || len(got) != 1 || got["vm.swappiness"]["value"] != "60" {
		t.Fatalf("Collect returned %v, %v", got, err)
	}
	before := snapshot.Item{"value": "15"}
	steps := c.Restore([]snapshot.Change{
		{Kind: snapshot.Changed, Key: "vm.swappiness", Before: before},
		{Kind: snapshot.Changed, Key: "vm.swappiness"},
		{Kind: snapshot.Removed, Key: "vm.swappiness", Before: before},
		{Kind: snapshot.Changed, Key: "kernel.hostname", Before: before},
	}, env)
	if len(steps) != 1 || steps[0].Section != "sysctl" || steps[0].Key != "vm.swappiness" || steps[0].Risk != Review {
		t.Fatalf("unexpected restore steps: %+v", steps)
	}
	if err := steps[0].Do(env); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "15" {
		t.Fatalf("restored value = %q, %v", b, err)
	}
}
