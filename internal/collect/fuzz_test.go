package collect

import (
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// The parsers read text that other programs (and, through names, other users) control. They must
// never crash hostundo, and what they accept must still pass the name checks used for commands.

func FuzzParseMountinfo(f *testing.F) {
	f.Add("36 35 98:0 / /mnt/data rw,noatime master:1 - ext4 /dev/sdb1 rw\n")
	f.Add("1 2 0:1 / /a\\040b\\134 rw - xfs /dev/x rw\n36 35 98:0 / /\\0 rw - ext4 /dev/sdb1 rw\n")
	f.Fuzz(func(t *testing.T, data string) {
		for k, it := range parseMountinfo(data) {
			_ = (mounts{}).Restore([]snapshot.Change{{Section: "mounts", Key: k, Kind: snapshot.Removed, Before: it}}, &Env{})
		}
	})
}

func FuzzParseProcNet(f *testing.F) {
	f.Add("  sl  local_address rem_address   st\n   0: 0100007F:0016 00000000:0000 0A 0\n")
	f.Fuzz(func(t *testing.T, data string) {
		parseProcNet(data, "tcp")
		parseProcNet(data, "tcp6")
	})
}

func FuzzParseDocker(f *testing.F) {
	f.Add([]byte(`[{"Name":"/web","Config":{"Image":"nginx","Env":["A=b"],"Labels":{}},"State":{"Status":"running"},"HostConfig":{"RestartPolicy":{"Name":"always"},"PortBindings":{"80/tcp":[{"HostIp":"::","HostPort":"8080"}]}},"Mounts":[{"Type":"bind","Source":"/srv","Destination":"/data","RW":false}]}]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		items, err := parseDocker(data)
		if err != nil {
			return
		}
		for name, it := range items {
			for _, s := range (docker{}).Restore([]snapshot.Change{{Section: "docker", Key: name, Kind: snapshot.Removed, Before: it}}, &Env{}) {
				if s.Risk != Manual && !containerRE.MatchString(name) {
					t.Fatalf("a runnable step for a container name that fails the check: %q", name)
				}
			}
		}
	})
}

func FuzzParseSystemd(f *testing.F) {
	f.Add("nginx.service enabled enabled\n", "nginx.service loaded active running nginx\n")
	f.Fuzz(func(t *testing.T, unitFiles, units string) {
		for k := range parseSystemd(unitFiles, units) {
			if !unitRE.MatchString(k) {
				t.Fatalf("parseSystemd accepted unit name %q", k)
			}
		}
	})
}
