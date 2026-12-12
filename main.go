// Command hostundo records a Linux host's state before an AI agent (or anyone) works on it, shows
// what changed afterwards, and builds a plan to undo it.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"time"

	"github.com/Chandan-yad/hostundo/internal/collect"
	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

var version = "dev" // set at release time with -ldflags "-X main.version=..."

const usage = `hostundo: see and undo what changed on a Linux server.

Usage:
  sudo hostundo snap [-label NAME]           record the host now
  sudo hostundo list                         list snapshots
  sudo hostundo diff [-json] [SNAP [SNAP2]]  what changed since SNAP (default: newest) or between two
  sudo hostundo restore [SNAP]               show the undo plan back to SNAP (dry run)
  sudo hostundo restore -apply [-yes] [-safe-only] [SNAP]
                                             save the current state, run the plan, check again
  sudo hostundo guard                        for agent hooks: report new changes since the newest
                                             snapshot on stderr and exit 2 (0: nothing new)
  sudo hostundo prune -keep N [-yes]         keep the newest N snapshots you took (and the
                                             automatic ones after them), delete the rest
  hostundo version

SNAP defaults to the newest snapshot you took (automatic auto-* ones are skipped).
diff exits 0 when nothing changed, 1 when something did, 2 on error.
Output never contains secret values or file contents.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, args := args[0], args[1:]
	if cmd == "version" {
		fmt.Fprintln(stdout, "hostundo", version)
		return 0
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "hostundo:", err)
		if cmd == "guard" {
			return 1 // agent hooks treat exit 2 as "tell the agent"; an error must not look like that
		}
		return 2
	}
	if runtime.GOOS != "linux" {
		return fail(errors.New("only Linux is supported"))
	}
	if os.Geteuid() != 0 {
		return fail(errors.New("needs root to see the whole host and to keep snapshots private: run it with sudo"))
	}
	store, err := snapshot.Open(snapshot.DefaultDir)
	if err != nil {
		return fail(err)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch cmd {
	case "snap":
		label := fs.String("label", "", "a short name for this snapshot, such as before-agent")
		if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
			return fail(errors.New("usage: hostundo snap [-label NAME]"))
		}
		if strings.HasPrefix(*label, snapshot.AutoPrefix) {
			return fail(fmt.Errorf("labels starting with %q are kept for snapshots hostundo takes itself", snapshot.AutoPrefix))
		}
		unlock, err := store.Lock()
		if err != nil {
			return fail(err)
		}
		defer unlock()
		return snap(ctx, store, *label, stdout, stderr)
	case "list":
		return list(store, stdout, stderr)
	case "diff":
		asJSON := fs.Bool("json", false, "print JSON (secret values are still hidden)")
		if err := fs.Parse(args); err != nil || fs.NArg() > 2 {
			return fail(errors.New("usage: hostundo diff [-json] [SNAP [SNAP2]]"))
		}
		return diff(ctx, store, fs.Args(), *asJSON, stdout, stderr)
	case "restore":
		apply := fs.Bool("apply", false, "run the plan (default: only show it)")
		yes := fs.Bool("yes", false, "with -apply: do not ask for confirmation")
		safeOnly := fs.Bool("safe-only", false, "with -apply: run only steps marked safe")
		if err := fs.Parse(args); err != nil || fs.NArg() > 1 {
			return fail(errors.New("usage: hostundo restore [-apply [-yes] [-safe-only]] [SNAP]"))
		}
		if *apply {
			unlock, err := store.Lock()
			if err != nil {
				return fail(err)
			}
			defer unlock()
		}
		return restore(ctx, store, fs.Args(), *apply, *yes, *safeOnly, stdin, stdout, stderr)
	case "guard":
		if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
			return fail(errors.New("usage: hostundo guard"))
		}
		return guard(ctx, store, stderr)
	case "prune":
		keep := fs.Int("keep", 0, "how many of the newest snapshots to keep (at least 1)")
		yes := fs.Bool("yes", false, "do not ask for confirmation")
		if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *keep < 1 {
			return fail(errors.New("usage: hostundo prune -keep N [-yes]  (N is at least 1)"))
		}
		unlock, err := store.Lock()
		if err != nil {
			return fail(err)
		}
		defer unlock()
		return prune(store, *keep, *yes, stdin, stdout, stderr)
	}
	fmt.Fprint(stderr, usage)
	return 2
}

func snap(ctx context.Context, store *snapshot.Store, label string, stdout, stderr io.Writer) int {
	id, err := snapshot.NewID(time.Now(), label)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	env := collect.HostEnv(store, true)
	s := collect.Take(ctx, env, id, label)
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, "hostundo: interrupted, nothing saved")
		return 2
	}
	if env.StoreErr != nil {
		fmt.Fprintf(stderr, "hostundo: could not store file contents (%v): nothing saved\n", env.StoreErr)
		return 2
	}
	if err := store.Save(s); err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	n := 0
	for _, items := range s.Sections {
		n += len(items)
	}
	fmt.Fprintf(stdout, "Saved snapshot %s: %d items in %d sections.\n", id, n, len(s.Sections))
	printWarnings(stderr, s.Warnings)
	return 0
}

func printWarnings(w io.Writer, warnings []string) {
	for _, m := range warnings {
		fmt.Fprintln(w, "  not recorded:", snapshot.Clean(m))
	}
}

func list(store *snapshot.Store, stdout, stderr io.Writer) int {
	ids, err := store.List()
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	if len(ids) == 0 {
		fmt.Fprintln(stdout, "No snapshots yet. Take one with: sudo hostundo snap -label before-agent")
	}
	for _, id := range ids {
		s, err := store.Load(id)
		if err != nil {
			fmt.Fprintf(stdout, "%s  (unreadable: %v)\n", id, err)
			continue
		}
		fmt.Fprintf(stdout, "%s  %s  %d sections\n", id, snapshot.Clean(s.Host), len(s.Sections))
	}
	return 0
}

// load returns the snapshot named by ids[i], or the newest one.
func load(store *snapshot.Store, ids []string, i int) (*snapshot.Snapshot, error) {
	if i < len(ids) {
		return store.Load(ids[i])
	}
	id, err := store.Latest()
	if err != nil {
		return nil, err
	}
	return store.Load(id)
}

func diff(ctx context.Context, store *snapshot.Store, ids []string, asJSON bool, stdout, stderr io.Writer) int {
	before, err := load(store, ids, 0)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	var after *snapshot.Snapshot
	if len(ids) == 2 {
		if after, err = store.Load(ids[1]); err != nil {
			fmt.Fprintln(stderr, "hostundo:", err)
			return 2
		}
	} else {
		after = collect.Take(ctx, collect.HostEnv(store, false), "now", "")
		printWarnings(stderr, after.Warnings)
	}
	changes := snapshot.Diff(before, after)
	if asJSON {
		if err := snapshot.RenderJSON(stdout, changes); err != nil {
			fmt.Fprintln(stderr, "hostundo:", err)
			return 2
		}
	} else {
		fmt.Fprintf(stdout, "Changes since %s:\n", before.ID)
		snapshot.Render(stdout, changes)
	}
	if len(changes) > 0 {
		return 1
	}
	return 0
}

func restore(ctx context.Context, store *snapshot.Store, ids []string, apply, yes, safeOnly bool, stdin io.Reader, stdout, stderr io.Writer) int {
	before, err := load(store, ids, 0)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	// With -apply the current state is kept as a snapshot first, so the restore can be undone too.
	label := ""
	if apply {
		label = snapshot.AutoPrefix + "before-restore"
	}
	nowID, err := snapshot.NewID(time.Now(), label)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	env := collect.HostEnv(store, apply)
	now := collect.Take(ctx, env, nowID, label)
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, "hostundo: interrupted, nothing was changed")
		return 2
	}
	printWarnings(stderr, now.Warnings)
	steps := collect.Plan(snapshot.Diff(before, now), env)
	fmt.Fprintf(stdout, "Undo plan back to %s:\n\n", before.ID)
	collect.PrintPlan(stdout, steps)
	if !apply {
		if len(steps) > 0 {
			fmt.Fprintln(stdout, "\nThis was a dry run. Run it with: sudo hostundo restore -apply", before.ID)
		}
		return 0
	}
	if len(steps) == 0 {
		return 0
	}
	if !yes && !confirm(stdin, stdout, "\nType 'yes' to run the safe and review steps above: ") {
		fmt.Fprintln(stdout, "Nothing was changed.")
		return 0
	}
	if env.StoreErr == nil {
		err = store.Save(now)
	} else {
		err = env.StoreErr
	}
	if err != nil {
		fmt.Fprintf(stderr, "hostundo: could not save the current state first (%v), so nothing was changed\n", err)
		return 2
	}
	fmt.Fprintf(stdout, "\nSaved the current state as %s. To undo this restore: sudo hostundo restore -apply %s\n\n", now.ID, now.ID)
	failed := collect.Apply(ctx, stdout, env, steps, safeOnly)

	left := snapshot.Diff(before, collect.Take(ctx, collect.HostEnv(store, false), "now", ""))
	fmt.Fprintln(stdout, "\nWhat still differs from", before.ID+":")
	snapshot.Render(stdout, left)
	if failed > 0 {
		fmt.Fprintf(stdout, "%d step(s) failed.\n", failed)
		return 1
	}
	return 0
}

func confirm(stdin io.Reader, stdout io.Writer, prompt string) bool {
	fmt.Fprint(stdout, prompt)
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	return strings.TrimSpace(answer) == "yes"
}

// guard is for agent hooks such as Claude Code's PostToolUse: after each command an agent runs, it
// reports the changes to the host since the newest snapshot that it has not reported before, on
// stderr with exit code 2, which Claude Code shows to the agent. A change that is undone and then
// made again is reported again. It exits 0 when there is nothing new and 1 on errors.
func guard(ctx context.Context, store *snapshot.Store, stderr io.Writer) int {
	id, err := store.Latest()
	var base *snapshot.Snapshot
	if err == nil {
		base, err = store.Load(id)
	}
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 1
	}
	now := collect.Take(ctx, collect.HostEnv(store, false), "now", "")
	if ctx.Err() != nil {
		return 1
	}
	state := "guard-" + id
	prev, err := store.ReadState(state)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 1
	}
	seen := map[string]bool{}
	for _, k := range strings.Split(string(prev), "\n") {
		seen[k] = true
	}
	var fresh []snapshot.Change
	var current []string
	for _, c := range snapshot.Diff(base, now) {
		b, _ := json.Marshal(c) // map keys are sorted, so equal changes give equal fingerprints
		sum := sha256.Sum256(b)
		k := hex.EncodeToString(sum[:])
		current = append(current, k)
		if !seen[k] {
			fresh = append(fresh, c)
		}
	}
	if err := store.WriteState(state, []byte(strings.Join(current, "\n"))); err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 1
	}
	if len(fresh) == 0 {
		return 0
	}
	fmt.Fprintf(stderr, "hostundo: the host changed (compared with snapshot %s):\n", id)
	snapshot.Render(stderr, fresh)
	fmt.Fprintf(stderr, "Check that this was intended. To undo everything since that snapshot: sudo hostundo restore %s\n", id)
	return 2
}

func prune(store *snapshot.Store, keep int, yes bool, stdin io.Reader, stdout, stderr io.Writer) int {
	ids, err := store.List()
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	drop := snapshot.PruneSet(ids, keep)
	for _, id := range drop {
		fmt.Fprintln(stdout, "  delete", id)
	}
	if len(drop) > 0 && !yes && !confirm(stdin, stdout, fmt.Sprintf("\nType 'yes' to delete these %d snapshot(s) for good: ", len(drop))) {
		fmt.Fprintln(stdout, "Nothing was deleted.")
		return 0
	}
	n, err := store.Prune(drop)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	fmt.Fprintf(stdout, "Deleted %d snapshot(s) and %d stored file content(s) that no remaining snapshot needs.\n", len(drop), n)
	return 0
}
