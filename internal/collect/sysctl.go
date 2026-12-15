package collect

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// sysctl records kernel tunables from /proc/sys for a curated allowlist of
// keys that are commonly changed on servers and workstations. Only keys in
// the allowlist are captured — /proc/sys is huge and most of it is noise.
type sysctl struct{}

func (sysctl) Name() string { return "sysctl" }

// sysctlAllowlist is the set of subtrees and individual keys worth recording.
// Each entry is a path under /proc/sys (with dots, as `sysctl` shows them).
var sysctlAllowlist = []string{
	"net.ipv4.ip_forward",
	"net.ipv4.tcp_congestion_control",
	"net.ipv4.tcp_fastopen",
	"net.ipv4.tcp_max_syn_backlog",
	"net.ipv4.tcp_mtu_probing",
	"net.ipv4.tcp_rmem",
	"net.ipv4.tcp_wmem",
	"net.ipv6.conf.all.disable_ipv6",
	"net.ipv6.conf.default.disable_ipv6",
	"kernel.sysrq",
	"kernel.core_uses_pid",
	"kernel.pid_max",
	"kernel.threads-max",
	"vm.swappiness",
	"vm.overcommit_memory",
	"vm.max_map_count",
	"fs.file-max",
	"fs.inotify.max_user_watches",
	"fs.inotify.max_user_instances",
}

func (sysctl) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	items := make(map[string]snapshot.Item)

	for _, key := range sysctlAllowlist {
		// Convert dotted sysctl name to /proc/sys path: "net.ipv4.ip_forward" → "net/ipv4/ip_forward"
		relPath := strings.ReplaceAll(key, ".", "/")
		fullPath := filepath.Join(env.Proc, "sys", relPath)

		data, err := os.ReadFile(fullPath)
		if err != nil {
			continue // key not available on this kernel — skip
		}
		val := strings.TrimSpace(string(data))
		items[key] = snapshot.Item{"value": val}
	}

	if len(items) == 0 {
		return nil, nil // no sysctl keys readable — omit section
	}
	return items, nil
}

func (sysctl) Restore(changes []snapshot.Change, env *Env) []Step {
	var steps []Step
	for _, ch := range changes {
		value, recorded := ch.Before["value"]
		if ch.Kind != snapshot.Changed || !recorded {
			continue
		}
		// Only restore keys that are in the allowlist (defense in depth).
		allowed := false
		for _, k := range sysctlAllowlist {
			if k == ch.Key {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}

		relPath := strings.ReplaceAll(ch.Key, ".", "/")
		fullPath := filepath.Join(env.Proc, "sys", relPath)
		steps = append(steps, Step{
			Section: "sysctl",
			Key:     ch.Key,
			Risk:    Review,
			Desc:    "sysctl " + ch.Key + " = " + value,
			Do: func(_ *Env) error {
				return os.WriteFile(fullPath, []byte(value), 0644)
			},
		})
	}
	return steps
}
