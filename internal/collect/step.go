package collect

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// Risk says how much to trust an undo step.
type Risk string

const (
	Safe   Risk = "safe"   // puts back exactly what was recorded
	Review Risk = "review" // usually right, but can have side effects: read it first
	Manual Risk = "manual" // hostundo only explains; it never runs these
)

// EnvFileArg stands in for the path of a private env file in Step.Argv.
const EnvFileArg = "\x00envfile"

// Step is one undo action. It either runs a program (Argv) or acts directly on the host (Do).
type Step struct {
	Section, Key string
	Risk         Risk
	Desc         string
	Argv         []string
	Dir          string   // working directory for Argv
	ExtraEnv     []string // added to the program's environment
	EnvFile      []string // KEY=value lines written to a private file passed as EnvFileArg
	Do           func(env *Env) error
}

// Command is the step's program as the user will see it. Env file contents are never shown.
func (s Step) Command() string {
	if s.Argv == nil {
		return ""
	}
	parts := make([]string, len(s.Argv))
	for i, a := range s.Argv {
		if a == EnvFileArg {
			parts[i] = fmt.Sprintf("<private env file: %d variables, values hidden>", len(s.EnvFile))
			continue
		}
		parts[i] = ShellQuote(snapshot.Clean(a))
	}
	cmd := strings.Join(parts, " ")
	if s.Dir != "" {
		cmd = "(cd " + ShellQuote(snapshot.Clean(s.Dir)) + " && " + cmd + ")"
	}
	return cmd
}

// ShellQuote quotes s for a POSIX shell when it holds anything but plain characters.
func ShellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PrintPlan writes the steps for a human to read.
func PrintPlan(w io.Writer, steps []Step) {
	if len(steps) == 0 {
		fmt.Fprintln(w, "Nothing to undo.")
		return
	}
	for i, s := range steps {
		fmt.Fprintf(w, "%3d. [%s] %s\n", i+1, s.Risk, snapshot.Clean(s.Desc))
		if c := s.Command(); c != "" {
			fmt.Fprintf(w, "       %s\n", c)
		}
	}
	n := map[Risk]int{}
	for _, s := range steps {
		n[s.Risk]++
	}
	fmt.Fprintf(w, "\n%d safe, %d review, %d manual (manual steps are never run)\n", n[Safe], n[Review], n[Manual])
}

// SamePlan reports whether two plans would run the same steps.
func SamePlan(a, b []Step) bool {
	return slices.EqualFunc(a, b, func(x, y Step) bool {
		return x.Section == y.Section && x.Key == y.Key && x.Risk == y.Risk && x.Desc == y.Desc && x.Dir == y.Dir &&
			slices.Equal(x.Argv, y.Argv) && slices.Equal(x.ExtraEnv, y.ExtraEnv) && slices.Equal(x.EnvFile, y.EnvFile) &&
			(x.Do == nil) == (y.Do == nil)
	})
}

// Apply runs the steps in order and returns how many failed. Manual steps are skipped, and so
// are review steps when safeOnly is set. A failed step does not stop the rest: one broken
// container should not leave every service down.
func Apply(ctx context.Context, w io.Writer, env *Env, steps []Step, safeOnly bool) int {
	failed := 0
	for i, s := range steps {
		if ctx.Err() != nil { // Ctrl-C means stop now, not "skip the commands but keep writing files"
			fmt.Fprintf(w, "Stopped: %d step(s) not run.\n", len(steps)-i)
			return failed + len(steps) - i
		}
		if s.Risk == Manual || (safeOnly && s.Risk == Review) {
			fmt.Fprintf(w, "%3d. skipped (%s): %s\n", i+1, s.Risk, snapshot.Clean(s.Desc))
			continue
		}
		fmt.Fprintf(w, "%3d. %s\n", i+1, snapshot.Clean(s.Desc))
		var err error
		if s.Do != nil {
			err = s.Do(env)
		} else {
			err = runStep(ctx, w, env, s)
		}
		if err != nil {
			failed++
			fmt.Fprintf(w, "     FAILED: %s\n", snapshot.Clean(err.Error()))
		}
	}
	return failed
}

func runStep(ctx context.Context, w io.Writer, env *Env, s Step) error {
	argv := append([]string(nil), s.Argv...)
	for i, a := range argv {
		if a != EnvFileArg {
			continue
		}
		f, err := os.CreateTemp(env.Store.TempDir(), "env-*") // 0600, inside the private store
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(strings.Join(s.EnvFile, "\n") + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		argv[i] = f.Name()
	}
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd, err := command(ctx, argv, s.ExtraEnv)
	if err != nil {
		return err
	}
	cmd.Dir = s.Dir
	cmd.Stdout = indent{w}
	cmd.Stderr = indent{w}
	return cmd.Run()
}

type indent struct{ w io.Writer }

func (i indent) Write(p []byte) (int, error) {
	for _, line := range strings.SplitAfter(string(p), "\n") {
		if line != "" {
			fmt.Fprint(i.w, "     | "+snapshot.Clean(strings.TrimSuffix(line, "\n"))+"\n")
		}
	}
	return len(p), nil
}
