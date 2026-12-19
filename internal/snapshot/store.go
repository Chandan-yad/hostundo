package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// DefaultDir is the only store location hostundo uses. It is deliberately not configurable: a
// flag or environment variable would let "sudo hostundo snap" write root-owned files anywhere.
const DefaultDir = "/var/lib/hostundo"

// Store keeps snapshots and file contents in a directory only its owner can read.
type Store struct{ dir string }

var blobRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Open opens the store at dir, creating it if needed, and refuses it unless it is private to the
// current user and no parent directory can be changed by anyone else.
func Open(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, fmt.Errorf("store path %q must be absolute and clean", dir)
	}
	if err := checkParents(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	for _, d := range []string{dir, s.path("snapshots"), s.path("blobs"), s.path("tmp"), s.path("state")} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := checkPrivateDir(d); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) path(parts ...string) string {
	return filepath.Join(append([]string{s.dir}, parts...)...)
}

// TempDir is a private directory for short-lived files such as container env files.
func (s *Store) TempDir() string { return s.path("tmp") }

// MinFreeSpace is the least free space, in bytes, a snapshot needs on the store's filesystem.
// The first snapshot copies every file under /etc (a few MB), so 100 MB leaves generous headroom
// while still refusing a nearly full disk before any collecting happens.
const MinFreeSpace = 100 << 20

// FreeSpace returns how many bytes are available to unprivileged users on the store's filesystem.
func (s *Store) FreeSpace() (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &st); err != nil {
		return 0, fmt.Errorf("checking free space in %s: %w", s.dir, err)
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// CheckFreeSpace refuses when the store's filesystem has less than MinFreeSpace free, so a snap
// fails at once instead of after reading every file under /etc.
func (s *Store) CheckFreeSpace() error {
	free, err := s.FreeSpace()
	if err != nil {
		return err
	}
	return checkFreeSpace(free)
}

func checkFreeSpace(free uint64) error {
	if free >= MinFreeSpace {
		return nil
	}
	return fmt.Errorf("only %d MB free in the snapshot store (need at least %d MB): free space, for example with 'sudo hostundo prune -keep N'",
		free>>20, uint64(MinFreeSpace>>20))
}

func checkPrivateDir(d string) error {
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s: not a directory (symlinks are refused)", d)
	}
	if uid, ok := owner(fi); !ok || uid != os.Geteuid() {
		return fmt.Errorf("%s: must be owned by uid %d", d, os.Geteuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s: mode %o lets other users in; run: chmod 700 %s", d, fi.Mode().Perm(), d)
	}
	return nil
}

// checkParents walks up from d and refuses any directory that another user could change, which
// would let them swap the store for one they control.
func checkParents(d string) error {
	for {
		fi, err := os.Stat(d)
		if err != nil {
			return err
		}
		uid, ok := owner(fi)
		if !ok || (uid != 0 && uid != os.Geteuid()) {
			return fmt.Errorf("%s: parent of the store is owned by uid %d", d, uid)
		}
		if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0 {
			return fmt.Errorf("%s: parent of the store is writable by other users", d)
		}
		p := filepath.Dir(d)
		if p == d {
			return nil
		}
		d = p
	}
}

func owner(fi fs.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// writeOnce writes data to final through a private temp file and a hard link, so a reader never
// sees a half-written file and an existing file is never replaced.
//
// It does not fsync. On ext4 any fsync waits for every other dirty file on the disk (a fresh Docker
// pull made one snapshot take a minute). A snapshot cut short by a crash is caught instead: blobs
// are checked against their SHA-256 on every read, and a truncated snapshot fails to decode.
func (s *Store) writeOnce(final string, data []byte) error {
	f, err := os.CreateTemp(s.TempDir(), "w-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Link(tmp, final)
}

// Save stores a snapshot. It never overwrites an existing one.
func (s *Store) Save(snap *Snapshot) error {
	if !ValidID(snap.ID) {
		return fmt.Errorf("invalid snapshot id %q", snap.ID)
	}
	c := *snap
	c.Checksum = ""
	sum, err := checksum(&c)
	if err != nil {
		return err
	}
	c.Checksum = sum
	data, err := json.Marshal(&c)
	if err != nil {
		return err
	}
	if err := s.writeOnce(s.path("snapshots", snap.ID+".json"), data); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("snapshot %s already exists", snap.ID)
		}
		return err
	}
	return nil
}

// Load reads one snapshot by ID.
func (s *Store) Load(id string) (*Snapshot, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("invalid snapshot id %q (see: hostundo list)", id)
	}
	data, err := s.readPrivate(s.path("snapshots", id+".json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no snapshot %s (see: hostundo list)", id)
		}
		return nil, err
	}
	var snap Snapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", id, err)
	}
	if snap.Version != FormatVersion || snap.ID != id {
		return nil, fmt.Errorf("snapshot %s: unsupported version %d or mismatched id", id, snap.Version)
	}
	if want := snap.Checksum; want != "" {
		snap.Checksum = ""
		if got, err := checksum(&snap); err != nil || got != want {
			return nil, fmt.Errorf("snapshot %s is corrupted or was tampered with (checksum mismatch)", id)
		}
		snap.Checksum = want
	}
	return &snap, nil
}

// checksum hashes a snapshot's JSON. encoding/json sorts map keys, so equal snapshots hash equally.
func checksum(snap *Snapshot) (string, error) {
	data, err := json.Marshal(snap)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), nil
}

// readPrivate reads a store file and refuses it if it is a symlink, is not owned by us, or is
// readable by others.
func (s *Store) readPrivate(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if uid, ok := owner(fi); !fi.Mode().IsRegular() || !ok || uid != os.Geteuid() || fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: not a private regular file", p)
	}
	var b bytes.Buffer
	_, err = b.ReadFrom(f)
	return b.Bytes(), err
}

// List returns the IDs of all snapshots, oldest first.
func (s *Store) List() ([]string, error) {
	ents, err := os.ReadDir(s.path("snapshots"))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if ok && ValidID(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Latest returns the newest snapshot ID a user took (automatic ones are skipped).
func (s *Store) Latest() (string, error) {
	ids, err := s.List()
	if err != nil {
		return "", err
	}
	for i := len(ids) - 1; i >= 0; i-- {
		if !IsAuto(ids[i]) {
			return ids[i], nil
		}
	}
	return "", errors.New("no snapshots yet: run 'sudo hostundo snap' first")
}

// Lock takes the store's lock, so two runs that write (snap, restore -apply, prune) never
// interleave. It fails at once rather than wait. Call the returned function to release it.
func (s *Store) Lock() (func(), error) {
	f, err := os.OpenFile(s.path("lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another hostundo snap, restore or prune is running; try again when it is done")
		}
		return nil, err
	}
	// Only lock holders write w-* (snapshots, blobs) and env-* (container secrets for a restore),
	// so any left now are from a run that was killed: remove them, secrets first of all.
	if ents, err := os.ReadDir(s.TempDir()); err == nil {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "w-") || strings.HasPrefix(e.Name(), "env-") {
				_ = os.Remove(filepath.Join(s.TempDir(), e.Name()))
			}
		}
	}
	return func() { f.Close() }, nil
}

var stateRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ReadState returns a small state file hostundo keeps (such as what guard already reported), or
// nil if it does not exist yet.
func (s *Store) ReadState(name string) ([]byte, error) {
	if !stateRE.MatchString(name) {
		return nil, fmt.Errorf("invalid state name %q", name)
	}
	data, err := s.readPrivate(s.path("state", name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// WriteState replaces a state file in one step (temp file, then rename).
func (s *Store) WriteState(name string, data []byte) error {
	if !stateRE.MatchString(name) {
		return fmt.Errorf("invalid state name %q", name)
	}
	f, err := os.CreateTemp(s.TempDir(), "s-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path("state", name))
}

// RemoveState deletes a state file. A missing one is not an error.
func (s *Store) RemoveState(name string) error {
	if !stateRE.MatchString(name) {
		return fmt.Errorf("invalid state name %q", name)
	}
	if err := os.Remove(s.path("state", name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Prune deletes snapshot drop (see PruneSet) and then every stored file content that no remaining
// snapshot needs. It refuses to delete anything if a remaining snapshot cannot be read, since it
// could not tell which contents that one needs. Hold Lock while calling it, or a snapshot being
// taken could lose contents it just stored.
func (s *Store) Prune(drop []string) (blobs int, err error) {
	ids, err := s.List()
	if err != nil {
		return 0, err
	}
	gone := map[string]bool{}
	for _, id := range drop {
		gone[id] = true
	}
	used := map[string]bool{}
	for _, id := range ids {
		if gone[id] {
			continue
		}
		snap, err := s.Load(id)
		if err != nil {
			return 0, fmt.Errorf("nothing deleted: %w", err)
		}
		for _, items := range snap.Sections {
			for _, it := range items {
				if h := it["sha256"]; h != "" {
					used[h] = true
				}
			}
		}
	}
	for _, id := range drop {
		if !ValidID(id) {
			return 0, fmt.Errorf("invalid snapshot id %q", id)
		}
		if err := os.Remove(s.path("snapshots", id+".json")); err != nil {
			return 0, err
		}
		_ = os.Remove(s.path("state", "guard-"+id))
	}
	ents, err := os.ReadDir(s.path("blobs"))
	if err != nil {
		return 0, err
	}
	for _, e := range ents {
		if blobRE.MatchString(e.Name()) && !used[e.Name()] {
			if err := os.Remove(s.path("blobs", e.Name())); err != nil {
				return blobs, err
			}
			blobs++
		}
	}
	return blobs, nil
}

// PruneSet returns the snapshots to delete (ids are oldest first) so that the newest keep
// snapshots a user took remain, together with every automatic one taken after the oldest of them.
// Automatic snapshots never push out one you took.
func PruneSet(ids []string, keep int) []string {
	n := 0
	for i := len(ids) - 1; i >= 0; i-- {
		if !IsAuto(ids[i]) {
			if n++; n == keep {
				return ids[:i]
			}
		}
	}
	return nil
}

// PutBlob stores file content under its SHA-256 and returns the hex digest.
func (s *Store) PutBlob(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	if _, err := os.Lstat(s.path("blobs", h)); err == nil {
		return h, nil // already stored by an earlier snapshot (GetBlob re-checks it on read)
	}
	err := s.writeOnce(s.path("blobs", h), data)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	return h, nil
}

// GetBlob returns stored content and checks it still matches its digest.
func (s *Store) GetBlob(h string) ([]byte, error) {
	if !blobRE.MatchString(h) {
		return nil, fmt.Errorf("invalid content id %q", h)
	}
	data, err := s.readPrivate(s.path("blobs", h))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != h {
		return nil, fmt.Errorf("stored content %s is corrupted or was tampered with", h)
	}
	return data, nil
}
