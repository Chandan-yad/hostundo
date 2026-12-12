package collect

import (
	"context"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// ports records listening TCP ports. A port that stopped listening is a symptom (a service or
// container went away), so this section explains changes but never undoes anything itself.
type ports struct{}

func (ports) Name() string { return "ports" }

const ephemeralStart = 32768

func (ports) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	out := map[string]snapshot.Item{}
	read := 0
	for _, name := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(filepath.Join(env.Proc, "net", name))
		if err != nil {
			continue // no IPv6 on this host is fine
		}
		read++
		for k, v := range parseProcNet(string(data), name) {
			out[k] = v
		}
	}
	if read == 0 {
		return nil, os.ErrNotExist
	}
	return out, nil
}

// parseProcNet reads /proc/net/tcp{,6}: "sl local_address rem_address st ...", where the local
// address is hex IP (32-bit little-endian words) and hex port, and state 0A is LISTEN.
func parseProcNet(data, proto string) map[string]snapshot.Item {
	out := map[string]snapshot.Item{}
	for _, line := range strings.Split(data, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != "0A" {
			continue
		}
		ipHex, portHex, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		port, err := strconv.ParseUint(portHex, 16, 16)
		raw, err2 := hex.DecodeString(ipHex)
		if err != nil || err2 != nil || (len(raw) != 4 && len(raw) != 16) || port >= ephemeralStart {
			continue
		}
		for i := 0; i < len(raw); i += 4 { // each 32-bit word is little-endian
			raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
		}
		key := proto + "/" + net.JoinHostPort(net.IP(raw).String(), strconv.FormatUint(port, 10))
		out[key] = snapshot.Item{"state": "listening"}
	}
	return out
}

func (ports) Restore([]snapshot.Change, *Env) []Step { return nil }
