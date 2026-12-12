package collect

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// mounts records real filesystems from /proc/self/mountinfo. Kernel and container plumbing
// (proc, cgroup, overlay, tmpfs, ...) is left out because it changes all the time.
type mounts struct{}

func (mounts) Name() string { return "mounts" }

var virtualFS = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "tmpfs": true, "securityfs": true,
	"cgroup": true, "cgroup2": true, "pstore": true, "bpf": true, "debugfs": true, "tracefs": true,
	"mqueue": true, "hugetlbfs": true, "configfs": true, "fusectl": true, "autofs": true,
	"binfmt_misc": true, "nsfs": true, "overlay": true, "squashfs": true, "ramfs": true,
	"rpc_pipefs": true, "efivarfs": true, "selinuxfs": true, "nfsd": true, "fuse.lxcfs": true,
	"fuse.gvfsd-fuse": true, "fuse.portal": true,
}

var ignoredMountDirs = []string{"/proc", "/sys", "/dev", "/run", "/snap", "/var/snap",
	"/var/lib/docker", "/var/lib/containerd", "/var/lib/kubelet"}

var (
	fstypeRE  = regexp.MustCompile(`^[a-z0-9._-]+$`)
	mountOpts = regexp.MustCompile(`^[A-Za-z0-9=,._:/@+-]*$`)
)

func (mounts) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	data, err := os.ReadFile(filepath.Join(env.Proc, "self", "mountinfo"))
	if err != nil {
		return nil, err
	}
	items := parseMountinfo(string(data))
	// A loop device is freed when it is unmounted, so remember the image file behind it.
	for _, it := range items {
		if m := loopRE.FindStringSubmatch(it["source"]); m != nil {
			b, err := os.ReadFile(filepath.Join(env.Sys, "block", "loop"+m[1], "loop", "backing_file"))
			if err == nil {
				it["backing_file"] = strings.TrimSpace(string(b))
			}
		}
	}
	return items, nil
}

var loopRE = regexp.MustCompile(`^/dev/loop([0-9]+)$`)

// parseMountinfo reads lines of the form
// ID PARENT MAJ:MIN ROOT MOUNTPOINT OPTIONS [OPTIONAL...] - FSTYPE SOURCE SUPEROPTIONS.
func parseMountinfo(data string) map[string]snapshot.Item {
	out := map[string]snapshot.Item{}
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || sep+2 >= len(f) {
			continue
		}
		mp, fstype := unescapeMount(f[4]), f[sep+1]
		if virtualFS[fstype] || underAny(mp, ignoredMountDirs) {
			continue
		}
		// A later line for the same mount point is stacked on top and is the one that counts.
		out[mp] = snapshot.Item{"source": unescapeMount(f[sep+2]), "fstype": fstype,
			"options": f[5], "root": unescapeMount(f[3])}
	}
	return out
}

// unescapeMount decodes the octal escapes the kernel uses for spaces and the like (\040).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func underAny(p string, dirs []string) bool {
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

func (mounts) Restore(changes []snapshot.Change, env *Env) []Step {
	var steps, unmounts []Step
	for _, c := range changes {
		mp := c.Key
		manual := func(desc string) Step { return Step{Section: "mounts", Key: mp, Risk: Manual, Desc: desc} }
		if !cleanAbs(mp) {
			steps = append(steps, manual("unusual mount point, left alone: "+mp))
			continue
		}
		switch c.Kind {
		case snapshot.Added:
			unmounts = append(unmounts, Step{Section: "mounts", Key: mp, Risk: Review,
				Desc: mp + " is a new mount: unmount it", Argv: []string{"umount", "--", mp}})
		case snapshot.Removed:
			it := c.Before
			if it["root"] != "/" {
				steps = append(steps, manual(mp+" was a bind or subvolume mount of "+it["source"]+" ("+it["root"]+"): mount it again by hand"))
				continue
			}
			if !fstypeRE.MatchString(it["fstype"]) || !mountOpts.MatchString(it["options"]) || !safeArgRE.MatchString(it["source"]) {
				steps = append(steps, manual(mp+" was mounted with unusual settings: mount it again by hand"))
				continue
			}
			src, opts := it["source"], it["options"]
			if bf := it["backing_file"]; bf != "" {
				if !cleanAbs(bf) {
					steps = append(steps, manual(mp+" was a loop mount of an unusual image path: mount it again by hand"))
					continue
				}
				src, opts = bf, opts+",loop"
			}
			steps = append(steps, Step{Section: "mounts", Key: mp, Risk: Review,
				Desc: mp + " is no longer mounted: mount " + src + " there again",
				Argv: []string{"mount", "-t", it["fstype"], "-o", opts, "--", src, mp}})
		case snapshot.Changed:
			steps = append(steps, manual(mp+" is mounted differently now ("+strings.Join(c.Fields(), ", ")+"): check it by hand"))
		}
	}
	// Mount parents before children; unmount children before parents.
	sort.SliceStable(unmounts, func(i, j int) bool { return unmounts[i].Key > unmounts[j].Key })
	return append(unmounts, steps...)
}
