package snapshot

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// Kind says how an item differs between two snapshots.
type Kind string

const (
	Added       Kind = "added"
	Removed     Kind = "removed"
	Changed     Kind = "changed"
	Unavailable Kind = "unavailable" // the section was collected on one side only
)

// Change is one difference between a recorded state (Before) and a later one (After).
type Change struct {
	Section string
	Key     string
	Kind    Kind
	Before  Item
	After   Item
}

// Fields lists the fields that differ, sorted.
func (c Change) Fields() []string {
	seen := map[string]bool{}
	var out []string
	for _, it := range []Item{c.Before, c.After} {
		for f := range it {
			if !seen[f] && c.Before[f] != c.After[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Diff compares a recorded snapshot with a later one. A section collected on only one side is
// reported as unavailable instead of as everything added or removed: if Docker was down when the
// snapshot was taken, that must not turn into a plan to delete every container.
func Diff(before, after *Snapshot) []Change {
	var out []Change
	for _, sec := range sectionNames(before, after) {
		a, okA := before.Sections[sec]
		b, okB := after.Sections[sec]
		if !okA || !okB {
			out = append(out, Change{Section: sec, Kind: Unavailable})
			continue
		}
		keys := map[string]bool{}
		for k := range a {
			keys[k] = true
		}
		for k := range b {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			ia, inA := a[k]
			ib, inB := b[k]
			switch {
			case !inA:
				out = append(out, Change{Section: sec, Key: k, Kind: Added, After: ib})
			case !inB:
				out = append(out, Change{Section: sec, Key: k, Kind: Removed, Before: ia})
			default:
				if c := (Change{Section: sec, Key: k, Kind: Changed, Before: ia, After: ib}); len(c.Fields()) > 0 {
					out = append(out, c)
				}
			}
		}
	}
	return out
}

func sectionNames(a, b *Snapshot) []string {
	set := map[string]bool{}
	for s := range a.Sections {
		set[s] = true
	}
	for s := range b.Sections {
		set[s] = true
	}
	var out []string
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// summaryField is the one field worth showing next to an added or removed item.
var summaryField = map[string]string{
	"docker": "image", "docker-volumes": "driver", "mounts": "source",
	"packages": "version", "systemd": "state", "files": "type",
}

// Clean makes text safe to print to a terminal: control characters (which could rewrite the
// screen, for example in a hostile file name) are shown escaped.
func Clean(s string) string {
	q := strconv.QuoteToGraphic(s)
	q = q[1 : len(q)-1]
	return strings.ReplaceAll(q, `\"`, `"`)
}

func shorten(s string) string {
	s = Clean(s)
	if r := []rune(s); len(r) > 80 { // cut whole characters, never half of one
		return string(r[:77]) + "..."
	}
	if s == "" {
		return "(none)"
	}
	return s
}

func describeField(c Change, f string) string {
	b, a := c.Before[f], c.After[f]
	switch {
	case IsSecret(f) && b == "":
		return Clean(f) + ": added (value hidden)"
	case IsSecret(f) && a == "":
		return Clean(f) + ": removed (value hidden)"
	case IsSecret(f):
		return Clean(f) + ": changed (value hidden)"
	case f == "sha256":
		return "content changed"
	}
	return fmt.Sprintf("%s: %s -> %s", Clean(f), shorten(b), shorten(a))
}

// Render writes changes as plain text. It never prints a secret value or file content.
func Render(w io.Writer, changes []Change) {
	if len(changes) == 0 {
		fmt.Fprintln(w, "No changes.")
		return
	}
	cur := ""
	counts := map[Kind]int{}
	for _, c := range changes {
		counts[c.Kind]++
		if c.Section != cur {
			cur = c.Section
			fmt.Fprintf(w, "\n%s\n", cur)
		}
		switch c.Kind {
		case Unavailable:
			fmt.Fprintln(w, "  ? could not compare: this section was collected only in one of the two states")
		case Added:
			fmt.Fprintf(w, "  + %s  (new%s)\n", Clean(c.Key), summary(c.Section, c.After))
		case Removed:
			fmt.Fprintf(w, "  - %s  (gone%s)\n", Clean(c.Key), summary(c.Section, c.Before))
		case Changed:
			parts := []string{}
			for _, f := range c.Fields() {
				parts = append(parts, describeField(c, f))
			}
			fmt.Fprintf(w, "  ~ %s  %s\n", Clean(c.Key), strings.Join(parts, "; "))
		}
	}
	fmt.Fprintf(w, "\n%d removed, %d added, %d changed, %d not comparable\n",
		counts[Removed], counts[Added], counts[Changed], counts[Unavailable])
}

func summary(section string, it Item) string {
	if v := it[summaryField[section]]; v != "" {
		return ", " + shorten(v)
	}
	return ""
}

// RenderJSON writes changes as JSON with every secret value replaced by "<hidden>".
func RenderJSON(w io.Writer, changes []Change) error {
	type out struct {
		Section string   `json:"section"`
		Key     string   `json:"key,omitempty"`
		Kind    Kind     `json:"kind"`
		Fields  []string `json:"changed_fields,omitempty"`
		Before  Item     `json:"before,omitempty"`
		After   Item     `json:"after,omitempty"`
	}
	list := make([]out, 0, len(changes))
	for _, c := range changes {
		list = append(list, out{c.Section, c.Key, c.Kind, c.Fields(), mask(c.Before), mask(c.After)})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(list)
}

func mask(it Item) Item {
	if it == nil {
		return nil
	}
	m := Item{}
	for k, v := range it {
		if IsSecret(k) {
			v = "<hidden>"
		}
		m[k] = v
	}
	return m
}
