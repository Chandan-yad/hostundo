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
	"syscall"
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
      -only SECTION[:KEY]  -skip SECTION[:KEY]
                                             with restore: undo only these changes, or all but
                                             these (repeatable; a KEY ending in / takes all under it)
  sudo hostundo guard                        for agent hooks: report new changes since the newest
                                             snapshot on stderr and exit 2 (0: nothing new)
  sudo hostundo prune -keep N [-yes]         keep the newest N snapshots you took (and the
                                             automatic ones after them), delete the rest
  hostundo version

SNAP defaults to the newest snapshot you took (automatic auto-* ones are skipped).
diff exits 0 when nothing changed, 1 when something did, 2 on error.
restore -apply exits 0 when the host matches SNAP afterwards (apart from what -only/-skip left out),
1 when something still differs or a step failed, 2 when it changed nothing because of an error.
Output never contains secret values or file contents.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
	if cmd != "guard" { // guard's stderr goes to the agent
		warnUnfinished(store, stderr)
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
		var o restoreOpts
		fs.Var(&o.only, "only", "undo only changes in SECTION or SECTION:KEY (repeatable; a KEY ending in / takes everything under it)")
		fs.Var(&o.skip, "skip", "leave changes in SECTION or SECTION:KEY as they are (repeatable)")
		if err := fs.Parse(args); err != nil || fs.NArg() > 1 {
			return fail(errors.New("usage: hostundo restore [-apply [-yes] [-safe-only]] [-only SECTION[:KEY]]... [-skip SECTION[:KEY]]... [SNAP]"))
		}
		o.apply, o.yes, o.safeOnly = *apply, *yes, *safeOnly
		if *apply {
			unlock, err := store.Lock()
			if err != nil {
				return fail(err)
			}
			defer unlock()
		}
		return restore(ctx, store, fs.Args(), o, stdin, stdout, stderr)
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
	if err := store.CheckFreeSpace(); err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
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

type restoreOpts struct {
	apply, yes, safeOnly bool
	only, skip           selector
}

func restore(ctx context.Context, store *snapshot.Store, ids []string, o restoreOpts, stdin io.Reader, stdout, stderr io.Writer) int {
	before, err := load(store, ids, 0)
	if err != nil {
		fmt.Fprintln(stderr, "hostundo:", err)
		return 2
	}
	// With -apply the current state is kept as a snapshot first, so the restore can be undone too.
	label := ""
	if o.apply {
		label = snapshot.AutoPrefix + "before-restore"
	}
	env := collect.HostEnv(store, o.apply)
	var now *snapshot.Snapshot
	take := func() bool {
		id, err := snapshot.NewID(time.Now(), label)
		if err != nil {
			fmt.Fprintln(stderr, "hostundo:", err)
			return false
		}
		if now = collect.Take(ctx, env, id, label); ctx.Err() != nil {
			fmt.Fprintln(stderr, "hostundo: interrupted, nothing was changed")
			return false
		}
		return true
	}
	plan := func() []collect.Step {
		todo, _ := o.split(snapshot.Diff(before, now))
		return collect.Plan(todo, env)
	}
	if !take() {
		return 2
	}
	printWarnings(stderr, now.Warnings)
	changes := snapshot.Diff(before, now)
	o.warnUnused(changes, stderr)
	steps := plan()
	fmt.Fprintf(stdout, "Undo plan back to %s:\n\n", before.ID)
	collect.PrintPlan(stdout, steps)
	if _, left := o.split(changes); len(left) > 0 {
		fmt.Fprintf(stdout, "\n%d change(s) left as they are (-only/-skip).\n", len(left))
	}
	if !o.apply {
		if len(steps) > 0 {
			fmt.Fprintln(stdout, "\nThis was a dry run. Run it with:", o.command(before.ID))
		}
		return 0
	}
	if len(steps) == 0 {
		return 0
	}
	if !o.yes {
		if !confirm(stdin, stdout, "\nType 'yes' to run the safe and review steps above: ") {
			fmt.Fprintln(stdout, "Nothing was changed.")
			return 0
		}
		// The host may have changed while the plan was on screen: run it only if it is still the plan.
		if !take() {
			return 2
		}
		if !collect.SamePlan(steps, plan()) {
			fmt.Fprintln(stderr, "hostundo: the host changed while the plan was on screen, so nothing was changed. Run it again to see the new plan.")
			return 2
		}
	}
	if env.StoreErr == nil {
		err = store.Save(now)
	} else {
		err = env.StoreErr
	}
	if err == nil {
		j, _ := json.Marshal(journal{Target: before.ID, Checkpoint: now.ID, Started: time.Now().UTC(),
			Only: o.only, Skip: o.skip, SafeOnly: o.safeOnly})
		err = store.WriteState(journalName, j)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hostundo: could not save the current state first (%v), so nothing was changed\n", err)
		return 2
	}
	fmt.Fprintf(stdout, "\nSaved the current state as %s. To undo this restore: sudo hostundo restore -apply %s\n\n", now.ID, now.ID)
	failed := collect.Apply(ctx, stdout, env, steps, o.safeOnly)
	if ctx.Err() != nil {
		fmt.Fprintf(stderr, "hostundo: interrupted. To finish: %s  To undo what it did: sudo hostundo restore -apply %s\n", o.command(before.ID), now.ID)
		return 1
	}

	diff, kept := o.split(snapshot.Diff(before, collect.Take(ctx, collect.HostEnv(store, false), "now", "")))
	if err := store.RemoveState(journalName); err != nil { // the restore ran to the end
		fmt.Fprintln(stderr, "hostundo: warning:", err)
	}
	fmt.Fprintln(stdout, "\nWhat still differs from", before.ID+":")
	snapshot.Render(stdout, diff)
	if len(kept) > 0 {
		fmt.Fprintf(stdout, "\nLeft as they are, as asked (-only/-skip): %d change(s).\n", len(kept))
	}
	switch {
	case failed > 0:
		fmt.Fprintf(stdout, "%d step(s) failed.\n", failed)
		return 1
	case len(diff) > 0:
		fmt.Fprintln(stdout, "Not everything is back: see above (manual steps, or review steps that -safe-only skipped).")
		return 1
	}
	return 0
}

// selector picks changes by SECTION or SECTION:KEY; a KEY ending in "/" matches that directory and
// everything under it.
type selector []string

func (s *selector) String() string { return strings.Join(*s, " ") }

func (s *selector) Set(v string) error {
	sec, _, _ := strings.Cut(v, ":")
	var names []string
	for _, c := range collect.All {
		if c.Name() == sec {
			*s = append(*s, v)
			return nil
		}
		names = append(names, c.Name())
	}
	return fmt.Errorf("unknown section %q (one of: %s)", sec, strings.Join(names, ", "))
}

func (s selector) match(c snapshot.Change) bool {
	for _, p := range s {
		sec, key, hasKey := strings.Cut(p, ":")
		dir, isDir := strings.CutSuffix(key, "/")
		if sec == c.Section && (!hasKey || key == c.Key || isDir && (c.Key == dir || strings.HasPrefix(c.Key, key))) {
			return true
		}
	}
	return false
}

// command is the restore -apply command line for these options, so a suggestion never drops a
// -skip the user gave (running it without would undo what they wanted to keep).
func (o restoreOpts) command(id string) string {
	cmd := "sudo hostundo restore -apply"
	if o.safeOnly {
		cmd += " -safe-only"
	}
	for _, p := range o.only {
		cmd += " -only " + collect.ShellQuote(snapshot.Clean(p))
	}
	for _, p := range o.skip {
		cmd += " -skip " + collect.ShellQuote(snapshot.Clean(p))
	}
	return cmd + " " + id
}

// split separates the changes to undo from those -only and -skip leave alone.
func (o restoreOpts) split(changes []snapshot.Change) (todo, left []snapshot.Change) {
	for _, c := range changes {
		if (len(o.only) > 0 && !o.only.match(c)) || o.skip.match(c) {
			left = append(left, c)
		} else {
			todo = append(todo, c)
		}
	}
	return todo, left
}

// warnUnused points out a -only or -skip that matches nothing, which is most likely a typo.
func (o restoreOpts) warnUnused(changes []snapshot.Change, stderr io.Writer) {
	for _, p := range append(append([]string{}, o.only...), o.skip...) {
		hit := false
		for _, c := range changes {
			hit = hit || selector{p}.match(c)
		}
		if !hit {
			fmt.Fprintf(stderr, "hostundo: note: %s matches no change\n", snapshot.Clean(p))
		}
	}
}

// journalName is the state file that exists while restore -apply runs. If it is still there
// later, that restore was killed, crashed or cut off by a reboot.
const journalName = "restore-journal"

type journal struct {
	Target     string    `json:"target"`
	Checkpoint string    `json:"checkpoint"`
	Started    time.Time `json:"started"`
	Only       []string  `json:"only,omitempty"`
	Skip       []string  `json:"skip,omitempty"`
	SafeOnly   bool      `json:"safe_only,omitempty"`
}

func warnUnfinished(store *snapshot.Store, stderr io.Writer) {
	data, err := store.ReadState(journalName)
	if err == nil && data == nil {
		return
	}
	var j journal
	if err != nil || json.Unmarshal(data, &j) != nil || !snapshot.ValidID(j.Target) || !snapshot.ValidID(j.Checkpoint) {
		fmt.Fprintln(stderr, "hostundo: warning: a restore did not finish, and its journal is unreadable")
		return
	}
	fmt.Fprintf(stderr, "hostundo: warning: the restore to %s started %s did not finish (killed, crashed or rebooted).\n"+
		"  To finish it:         %s\n"+
		"  To undo what it did:  sudo hostundo restore -apply %s\n",
		j.Target, j.Started.Local().Format(time.DateTime),
		restoreOpts{only: j.Only, skip: j.Skip, safeOnly: j.SafeOnly}.command(j.Target), j.Checkpoint)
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
