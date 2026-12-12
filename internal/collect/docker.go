package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// docker records every container (running or not) with the settings needed to re-create it.
type docker struct{}

func (docker) Name() string { return "docker" }

var (
	containerRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	composeRE   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	safeArgRE   = regexp.MustCompile(`^[^-\x00-\x1f\x7f]`) // must not look like a flag or hold control characters
)

type inspect struct {
	Name   string
	Config struct {
		Image      string
		Env        []string
		Cmd        []string
		Entrypoint []string
		User       string
		WorkingDir string
		Labels     map[string]string
	}
	State      struct{ Status string }
	HostConfig struct {
		RestartPolicy struct {
			Name              string
			MaximumRetryCount int
		}
		NetworkMode  string
		Privileged   bool
		PortBindings map[string][]struct{ HostIp, HostPort string }
	}
	Mounts []struct {
		Type, Name, Source, Destination string
		RW                              bool
	}
}

func (docker) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	if !env.Has("docker") {
		return nil, errors.New("docker not found")
	}
	ids, err := env.Run(ctx, []string{"docker", "ps", "-aq", "--no-trunc"})
	if err != nil {
		return nil, err
	}
	list := strings.Fields(string(ids))
	if len(list) == 0 {
		return map[string]snapshot.Item{}, nil
	}
	out, err := env.Run(ctx, append([]string{"docker", "inspect", "--"}, list...))
	if err != nil {
		return nil, err
	}
	return parseDocker(out)
}

func parseDocker(data []byte) (map[string]snapshot.Item, error) {
	var all []inspect
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	out := map[string]snapshot.Item{}
	for _, c := range all {
		it := snapshot.Item{"image": c.Config.Image, "state": containerState(c.State.Status)}
		set := func(k, v string) {
			if v != "" {
				it[k] = v
			}
		}
		rp := c.HostConfig.RestartPolicy
		if rp.Name == "on-failure" && rp.MaximumRetryCount > 0 {
			rp.Name = fmt.Sprintf("on-failure:%d", rp.MaximumRetryCount)
		}
		if rp.Name != "no" {
			set("restart", rp.Name)
		}
		set("network", c.HostConfig.NetworkMode)
		set("user", c.Config.User)
		set("workdir", c.Config.WorkingDir)
		if c.HostConfig.Privileged {
			it["privileged"] = "true"
		}
		if len(c.Config.Cmd) > 0 {
			b, _ := json.Marshal(c.Config.Cmd)
			it["cmd"] = string(b)
		}
		if len(c.Config.Entrypoint) > 0 {
			b, _ := json.Marshal(c.Config.Entrypoint)
			it["entrypoint"] = string(b)
		}
		for port, binds := range c.HostConfig.PortBindings {
			var hs []string
			for _, b := range binds {
				hs = append(hs, b.HostIp+":"+b.HostPort)
			}
			sort.Strings(hs)
			it["port."+port] = strings.Join(hs, ",")
		}
		for _, m := range c.Mounts {
			src := m.Source
			if m.Type == "volume" {
				src = m.Name
			}
			mode := "ro"
			if m.RW {
				mode = "rw"
			}
			it["mount."+m.Destination] = m.Type + ":" + src + ":" + mode
		}
		l := c.Config.Labels
		set("compose.project", l["com.docker.compose.project"])
		set("compose.service", l["com.docker.compose.service"])
		set("compose.workdir", l["com.docker.compose.project.working_dir"])
		set("compose.files", l["com.docker.compose.project.config_files"])
		for _, kv := range c.Config.Env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				it[snapshot.SecretPrefix+k] = v
			}
		}
		out[strings.TrimPrefix(c.Name, "/")] = it
	}
	return out, nil
}

func containerState(s string) string {
	switch s {
	case "running", "paused", "restarting":
		return s
	}
	return "stopped"
}

func (docker) Restore(changes []snapshot.Change, env *Env) []Step {
	var steps []Step
	for _, c := range changes {
		name := c.Key
		manual := func(desc string) Step { return Step{Section: "docker", Key: name, Risk: Manual, Desc: desc} }
		if !containerRE.MatchString(name) {
			steps = append(steps, manual("unusual container name, left alone: "+name))
			continue
		}
		switch c.Kind {
		case snapshot.Added:
			steps = append(steps, Step{Section: "docker", Key: name, Risk: Review,
				Desc: "container " + name + " is new: remove it", Argv: []string{"docker", "rm", "-f", "--", name}})
		case snapshot.Removed:
			steps = append(steps, recreate(name, c.Before))
		case snapshot.Changed:
			fields := c.Fields()
			if len(fields) == 1 && fields[0] == "state" {
				if s := stateStep(name, c.Before["state"], c.After["state"]); s != nil {
					steps = append(steps, *s)
				}
				continue
			}
			steps = append(steps, manual(fmt.Sprintf(
				"container %s was re-created with different settings (%s): re-create it from its compose file or remove it and run it again", name, strings.Join(fields, ", "))))
		}
	}
	return steps
}

func stateStep(name, was, now string) *Step {
	s := &Step{Section: "docker", Key: name}
	switch {
	case was == "running" && now == "paused":
		s.Risk, s.Desc, s.Argv = Safe, "container "+name+" was running and is paused: unpause it", []string{"docker", "unpause", "--", name}
	case was == "running":
		s.Risk, s.Desc, s.Argv = Safe, "container "+name+" was running and is "+now+": start it", []string{"docker", "start", "--", name}
	case was == "stopped":
		s.Risk, s.Desc, s.Argv = Review, "container "+name+" was stopped and is "+now+": stop it", []string{"docker", "stop", "--", name}
	default:
		return nil
	}
	return s
}

// recreate brings back a deleted container: through Compose when Compose made it (exact), or
// through docker run with the recorded settings (close, but not every option is kept).
func recreate(name string, it snapshot.Item) Step {
	step := Step{Section: "docker", Key: name, Risk: Review}
	if p, svc, dir := it["compose.project"], it["compose.service"], it["compose.workdir"]; p != "" && svc != "" && dir != "" {
		argv := []string{"docker", "compose", "-p", p}
		ok := composeRE.MatchString(p) && composeRE.MatchString(svc) && cleanAbs(dir)
		for _, f := range strings.Split(it["compose.files"], ",") {
			ok = ok && cleanAbs(f)
			argv = append(argv, "-f", f)
		}
		if !ok {
			return Step{Section: "docker", Key: name, Risk: Manual,
				Desc: "container " + name + " came from Docker Compose with unusual names or paths: run 'docker compose up -d' in its project by hand"}
		}
		step.Desc = "container " + name + " is gone: re-create it with Docker Compose (service " + svc + "; uses the compose file as it is now)"
		step.Argv, step.Dir = append(argv, "up", "-d", "--no-deps", "--", svc), dir
		return step
	}

	image := it["image"]
	argv := []string{"docker", "run", "-d", "--name", name}
	add := func(flag, v string) {
		if v != "" {
			argv = append(argv, flag, v)
		}
	}
	add("--restart", it["restart"])
	if n := it["network"]; n != "default" && n != "bridge" {
		add("--network", n)
	}
	add("--user", it["user"])
	add("--workdir", it["workdir"])
	if it["privileged"] == "true" {
		argv = append(argv, "--privileged")
	}
	var bad []string
	for _, k := range sortedKeys(it) {
		v := it[k]
		switch {
		case strings.HasPrefix(k, "port."):
			for _, hb := range strings.Split(v, ",") {
				// The port never holds a colon; the IP may ("::").
				i := strings.LastIndex(hb, ":")
				if i < 0 {
					bad = append(bad, k)
					continue
				}
				ip, hostPort := hb[:i], hb[i+1:]
				if strings.Contains(ip, ":") {
					ip = "[" + ip + "]"
				}
				spec := strings.TrimPrefix(k, "port.")
				if hostPort != "" {
					spec = hostPort + ":" + spec
				}
				if ip != "" {
					spec = ip + ":" + spec
				}
				add("-p", spec)
			}
		case strings.HasPrefix(k, "mount."):
			dst := strings.TrimPrefix(k, "mount.")
			typ, rest, _ := strings.Cut(v, ":")
			i := strings.LastIndex(rest, ":")
			if i < 0 {
				bad = append(bad, k)
				continue
			}
			src, mode := rest[:i], rest[i+1:]
			switch typ {
			case "bind", "volume":
				spec := src + ":" + dst
				if mode == "ro" {
					spec += ":ro"
				}
				add("-v", spec)
			case "tmpfs":
				add("--tmpfs", dst)
			default:
				bad = append(bad, k)
			}
		case snapshot.IsSecret(k):
			if strings.ContainsAny(v, "\n\r") {
				bad = append(bad, k)
			}
			step.EnvFile = append(step.EnvFile, strings.TrimPrefix(k, snapshot.SecretPrefix)+"="+v)
		}
	}
	if len(step.EnvFile) > 0 {
		argv = append(argv, "--env-file", EnvFileArg)
	}
	var entry, cmd []string
	_ = json.Unmarshal([]byte(it["entrypoint"]), &entry)
	_ = json.Unmarshal([]byte(it["cmd"]), &cmd)
	if len(entry) > 0 {
		add("--entrypoint", entry[0])
		cmd = append(entry[1:], cmd...)
	}
	argv = append(argv, image)
	argv = append(argv, cmd...)
	if len(bad) > 0 || !safeArgRE.MatchString(image) {
		return Step{Section: "docker", Key: name, Risk: Manual,
			Desc: "container " + name + " is gone and some of its settings cannot be passed to docker run (" + strings.Join(bad, ", ") + "): re-create it by hand"}
	}
	step.Desc = "container " + name + " is gone: run it again with its recorded image, env, ports, mounts, network and restart policy (other options such as capabilities or limits are not kept)"
	step.Argv = argv
	return step
}

func cleanAbs(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && safeArgRE.MatchString(p)
}

func sortedKeys(it snapshot.Item) []string {
	ks := make([]string, 0, len(it))
	for k := range it {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// dockerVolumes records named volumes. Deleted volume data cannot be brought back, so this
// section only reports.
type dockerVolumes struct{}

func (dockerVolumes) Name() string { return "docker-volumes" }

func (dockerVolumes) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	if !env.Has("docker") {
		return nil, errors.New("docker not found")
	}
	out, err := env.Run(ctx, []string{"docker", "volume", "ls", "--format", "{{.Name}}\t{{.Driver}}"})
	if err != nil {
		return nil, err
	}
	items := map[string]snapshot.Item{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, driver, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
			items[name] = snapshot.Item{"driver": driver}
		}
	}
	return items, nil
}

func (dockerVolumes) Restore(changes []snapshot.Change, env *Env) []Step {
	var steps []Step
	for _, c := range changes {
		desc := "volume " + c.Key + " changed driver: check it by hand"
		switch c.Kind {
		case snapshot.Removed:
			desc = "volume " + c.Key + " was deleted: its data is gone unless you have a backup (a re-created container gets an empty one)"
		case snapshot.Added:
			desc = "volume " + c.Key + " is new: not removed automatically because it may hold data"
		}
		steps = append(steps, Step{Section: "docker-volumes", Key: c.Key, Risk: Manual, Desc: desc})
	}
	return steps
}
