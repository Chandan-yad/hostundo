package collect

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// systemd records each service, socket and timer as its enabled state plus running / failed /
// stopped.
type systemd struct{}

func (systemd) Name() string { return "systemd" }

var unitRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]+\.(service|socket|timer)$`)

const unitTypes = "--type=service,socket,timer"

func (systemd) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	if !env.Has("systemctl") {
		return nil, errors.New("systemctl not found")
	}
	files, err := env.Run(ctx, []string{"systemctl", "list-unit-files", unitTypes, "--no-legend", "--no-pager"})
	if err != nil {
		return nil, err
	}
	units, err := env.Run(ctx, []string{"systemctl", "list-units", unitTypes, "--all", "--no-legend", "--no-pager", "--plain"})
	if err != nil {
		return nil, err
	}
	return parseSystemd(string(files), string(units)), nil
}

// parseSystemd merges list-unit-files (UNIT STATE [PRESET]) and list-units
// (UNIT LOAD ACTIVE SUB DESCRIPTION).
func parseSystemd(unitFiles, units string) map[string]snapshot.Item {
	out := map[string]snapshot.Item{}
	for _, line := range strings.Split(unitFiles, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && unitRE.MatchString(f[0]) {
			out[f[0]] = snapshot.Item{"enabled": f[1], "state": "stopped"}
		}
	}
	for _, line := range strings.Split(units, "\n") {
		f := strings.Fields(strings.TrimLeft(line, "●* "))
		if len(f) < 4 || !unitRE.MatchString(f[0]) {
			continue
		}
		it, known := out[f[0]]
		state := unitState(f[2])
		if !known {
			// A unit with no unit file of its own (an instance like systemd-fsck@sda1, or a generated
			// one) that is stopped can be unloaded by systemd at any time, which is not a change.
			if f[1] == "not-found" || state == "stopped" {
				continue
			}
			it = snapshot.Item{}
			out[f[0]] = it
		}
		it["state"] = state
	}
	return out
}

// unitState folds systemd's many states into three, so a one-shot job that ran and exited
// between two snapshots is not reported as a change.
func unitState(active string) string {
	switch active {
	case "active", "reloading":
		return "running"
	case "failed":
		return "failed"
	}
	return "stopped"
}

func (systemd) Restore(changes []snapshot.Change, env *Env) []Step {
	var steps []Step
	for _, c := range changes {
		u := c.Key
		ctl := func(risk Risk, desc string, args ...string) Step {
			return Step{Section: "systemd", Key: u, Risk: risk, Desc: desc,
				Argv: append(append([]string{"systemctl"}, args...), "--", u)}
		}
		if !unitRE.MatchString(u) {
			steps = append(steps, Step{Section: "systemd", Key: u, Risk: Manual, Desc: "unusual unit name, left alone: " + u})
			continue
		}
		if c.Kind == snapshot.Added {
			if c.After["enabled"] == "enabled" || c.After["state"] == "running" {
				steps = append(steps, ctl(Review, u+" is new: disable and stop it", "disable", "--now"))
			}
			continue
		}
		risk := Safe
		note := ""
		if c.Kind == snapshot.Removed {
			risk, note = Review, " (its unit file is missing now: this works only if a file or package step above brings it back)"
		}
		was, now := c.Before["enabled"], c.After["enabled"]
		if was != now {
			if now == "masked" && was != "masked" {
				steps = append(steps, ctl(risk, u+" was masked: unmask it"+note, "unmask"))
			}
			switch was {
			case "enabled":
				steps = append(steps, ctl(risk, u+" was enabled: enable it again"+note, "enable"))
			case "disabled":
				steps = append(steps, ctl(risk, u+" was disabled: disable it again"+note, "disable"))
			case "masked":
				steps = append(steps, ctl(risk, u+" was masked: mask it again", "mask"))
			default:
				if now != "masked" {
					steps = append(steps, Step{Section: "systemd", Key: u, Risk: Manual,
						Desc: u + " enabled state went from " + orNone(was) + " to " + orNone(now) + "; set it back by hand"})
				}
			}
		}
		switch was, now := c.Before["state"], c.After["state"]; {
		case was == now || was == "failed":
		case was == "running":
			steps = append(steps, ctl(risk, u+" was running and is now "+orNone(now)+": restart it"+note, "restart"))
		case now == "running":
			steps = append(steps, ctl(Review, u+" was stopped and is now running: stop it", "stop"))
		}
	}
	return steps
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
