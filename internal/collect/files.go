package collect

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// files records every file, directory and symlink under FileRoots, and keeps the content of
// files up to maxSaved bytes so they can be written back.
type files struct{}

func (files) Name() string { return "files" }

const maxSaved = 4 << 20

func (files) Collect(ctx context.Context, env *Env) (map[string]snapshot.Item, error) {
	out := map[string]snapshot.Item{}
	for _, root := range env.FileRoots {
		if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				out[p] = snapshot.Item{"type": "unreadable"}
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			fi, err := d.Info() // lstat: symlinks are recorded, never followed
			if err != nil {
				out[p] = snapshot.Item{"type": "unreadable"}
				return nil
			}
			out[p] = fileItem(p, fi, env)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func fileItem(p string, fi fs.FileInfo, env *Env) snapshot.Item {
	it := snapshot.Item{"mode": fmt.Sprintf("%04o", unixMode(fi.Mode()))}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		it["uid"] = strconv.FormatUint(uint64(st.Uid), 10)
		it["gid"] = strconv.FormatUint(uint64(st.Gid), 10)
	}
	switch {
	case fi.Mode().IsDir():
		it["type"] = "dir"
	case fi.Mode()&fs.ModeSymlink != 0:
		it["type"] = "symlink"
		it["target"], _ = os.Readlink(p)
	case fi.Mode().IsRegular():
		it["type"] = "file"
		sum, saved, err := hashFile(p, env)
		switch {
		case err != nil:
			it["content"] = "not saved: unreadable"
		case !saved:
			it["sha256"], it["content"] = sum, "not saved: larger than 4 MiB"
		default:
			it["sha256"] = sum
		}
	default:
		it["type"] = "other"
	}
	return it
}

// hashFile hashes a file and, when it is small enough and env.SaveBlobs is set, stores it.
func hashFile(p string, env *Env) (sum string, saved bool, err error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSaved+1))
	if err != nil {
		return "", false, err
	}
	if len(data) <= maxSaved {
		if env.SaveBlobs {
			sum, err = env.Store.PutBlob(data)
			if err != nil && env.StoreErr == nil {
				env.StoreErr = err // a full disk must fail the snapshot, not quietly drop file contents
			}
			return sum, err == nil, err
		}
		s := sha256.Sum256(data)
		return hex.EncodeToString(s[:]), true, nil
	}
	h := sha256.New()
	h.Write(data)
	if _, err := io.Copy(h, f); err != nil {
		return "", false, err
	}
	return hex.EncodeToString(h.Sum(nil)), false, nil
}

func unixMode(m fs.FileMode) uint32 {
	u := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		u |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		u |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		u |= 0o1000
	}
	return u
}

func goMode(u uint64) fs.FileMode {
	m := fs.FileMode(u & 0o777)
	if u&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if u&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if u&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

func (files) Restore(changes []snapshot.Change, env *Env) []Step {
	var puts, removes []Step
	for _, c := range changes {
		p := c.Key
		step := Step{Section: "files", Key: p}
		if !cleanAbs(p) || !underAny(p, env.FileRoots) || strings.ContainsAny(p, "\x00") {
			step.Risk, step.Desc = Manual, "path outside the recorded directories, left alone: "+p
			puts = append(puts, step)
			continue
		}
		if c.Kind == snapshot.Added {
			step.Risk, step.Desc = Review, p+" is new: delete it"
			step.Do = func(*Env) error { return removePath(p, env.FileRoots) }
			removes = append(removes, step)
			continue
		}
		was, now := c.Before, c.After
		step.Risk = Safe
		switch {
		case was["type"] == "file" && was["content"] != "":
			step.Risk, step.Desc = Manual, p+" changed but its old content was "+was["content"]+": restore it from a backup"
		case was["type"] == "file" || was["type"] == "symlink" || was["type"] == "dir":
			if now != nil && now["type"] == "dir" && was["type"] != "dir" {
				step.Risk, step.Desc = Manual, p+" is a directory now: move it away by hand, then run restore again"
				break
			}
			if now != nil && now["type"] == was["type"] && now["sha256"] == was["sha256"] && now["target"] == was["target"] {
				step.Desc = p + ": put back owner and mode (" + was["uid"] + ":" + was["gid"] + " " + was["mode"] + ")"
			} else {
				step.Desc = p + ": put back the recorded " + was["type"]
			}
			step.Do = func(*Env) error { return restorePath(p, was, env) }
		default:
			step.Risk, step.Desc = Manual, p+" was a special file or unreadable: check it by hand"
		}
		puts = append(puts, step)
	}
	// Parents before children when creating, children before parents when deleting.
	sort.SliceStable(puts, func(i, j int) bool { return puts[i].Key < puts[j].Key })
	sort.SliceStable(removes, func(i, j int) bool { return removes[i].Key > removes[j].Key })
	return append(puts, removes...)
}

// checkParents refuses a path whose parent directories are missing or are symlinks, so a
// symlink planted in /etc cannot redirect a root-owned write somewhere else.
func checkParents(p string, roots []string) error {
	var root string
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, r+"/") {
			root = r
		}
	}
	if root == "" {
		return fmt.Errorf("%s is outside %v", p, roots)
	}
	for d := filepath.Dir(p); ; d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		if err != nil {
			return fmt.Errorf("parent %s: %w", d, err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("parent %s is not a plain directory (symlink?), refusing to write through it", d)
		}
		if d == root || d == "/" {
			return nil
		}
	}
}

func restorePath(p string, it snapshot.Item, env *Env) error {
	if err := checkParents(p, env.FileRoots); err != nil {
		return err
	}
	mode, err := strconv.ParseUint(it["mode"], 8, 32)
	if err != nil {
		return fmt.Errorf("bad recorded mode %q", it["mode"])
	}
	uid, err1 := strconv.Atoi(it["uid"])
	gid, err2 := strconv.Atoi(it["gid"])
	if err1 != nil || err2 != nil {
		return errors.New("recorded owner is missing")
	}
	dir := filepath.Dir(p)
	switch it["type"] {
	case "dir":
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if fi, err := os.Lstat(p); err != nil {
			return err
		} else if !fi.IsDir() {
			return fmt.Errorf("%s is no longer a directory, refusing to change its owner and mode", p)
		}
		return fixMeta(p, uid, gid, goMode(mode))
	case "symlink":
		// A random name: a predictable one could be planted by a user who can write to this directory.
		tmp := filepath.Join(dir, ".hostundo-"+rand.Text()+"-link")
		if err := os.Symlink(it["target"], tmp); err != nil {
			return err
		}
		if err := os.Lchown(tmp, uid, gid); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			return err
		}
		return nil
	}
	// A regular file: unchanged content only needs its owner and mode fixed.
	if cur, err := os.Lstat(p); err == nil && cur.Mode().IsRegular() {
		if sum, _, err := hashFile(p, &Env{}); err == nil && sum == it["sha256"] {
			return fixMeta(p, uid, gid, goMode(mode))
		}
	}
	data, err := env.Store.GetBlob(it["sha256"]) // checks the digest again
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".hostundo-*") // O_EXCL, 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	// Owner before mode: chown clears setuid and setgid bits.
	if err := f.Chown(uid, gid); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(goMode(mode)); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil { // replaces a symlink itself, never its target
		return err
	}
	ok = true
	return nil
}

// fixMeta sets owner and mode through a file descriptor opened without following symlinks.
func fixMeta(p string, uid, gid int, mode fs.FileMode) error {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	return f.Chmod(mode)
}

func removePath(p string, roots []string) error {
	if err := checkParents(p, roots); err != nil {
		return err
	}
	return os.Remove(p) // never recursive: a directory must be empty
}
