package knot

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Just enough of Git to push a snapshot of files as one commit: blobs, trees
// and a commit in a pack without deltas. Everything is sent each time; the
// knot repacks, so unchanged files take no space for long.

// ID is the name of a Git object, in hex. The knot makes SHA-1 repositories
// (KNOT_GIT_OBJECT_FORMAT in infra/atproto/knot.yaml).
type ID string

const zeroID ID = "0000000000000000000000000000000000000000"

func parseID(s string) (ID, error) {
	if len(s) != len(zeroID) || strings.Trim(s, "0123456789abcdef") != "" {
		return "", fmt.Errorf("knot: %.60q is not a SHA-1 object name", s)
	}
	return ID(s), nil
}

type objectType byte

const (
	commitObject objectType = 1
	treeObject   objectType = 2
	blobObject   objectType = 3
)

var typeNames = map[objectType]string{commitObject: "commit", treeObject: "tree", blobObject: "blob"}

type object struct {
	typ  objectType
	size int
	data []byte // compressed
}

// Snapshot is a set of files on its way to becoming a commit.
type Snapshot struct {
	objects map[ID]object
	order   []ID
	root    *dir
	files   int
	zip     *zlib.Writer // reused: each one takes about 1 MiB
}

type dir struct {
	dirs  map[string]*dir
	files map[string]file
}

type file struct {
	id   ID
	exec bool
}

func newDir() *dir { return &dir{dirs: map[string]*dir{}, files: map[string]file{}} }

func NewSnapshot() *Snapshot {
	return &Snapshot{objects: map[ID]object{}, root: newDir(), zip: zlib.NewWriter(nil)}
}

func (s *Snapshot) put(t objectType, data []byte) ID {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", typeNames[t], len(data))
	h.Write(data)
	id := ID(hex.EncodeToString(h.Sum(nil)))
	if _, ok := s.objects[id]; !ok {
		var b bytes.Buffer
		s.zip.Reset(&b)
		s.zip.Write(data) // a bytes.Buffer takes everything
		s.zip.Close()
		s.objects[id] = object{t, len(data), b.Bytes()}
		s.order = append(s.order, id)
	}
	return id
}

var errPathClash = errors.New("knot: the same path is a file and a folder")

// Add puts a file in the snapshot, in place of an earlier one at that path.
// The path is clean: segments joined by "/", none of them empty, "." or "..".
func (s *Snapshot) Add(path string, data []byte, exec bool) error {
	d := s.root
	segs := strings.Split(path, "/")
	for _, seg := range segs[:len(segs)-1] {
		if _, ok := d.files[seg]; ok {
			return errPathClash
		}
		next := d.dirs[seg]
		if next == nil {
			next = newDir()
			d.dirs[seg] = next
		}
		d = next
	}
	name := segs[len(segs)-1]
	if d.dirs[name] != nil {
		return errPathClash
	}
	if _, ok := d.files[name]; !ok {
		s.files++
	}
	d.files[name] = file{s.put(blobObject, data), exec}
	return nil
}

func (s *Snapshot) Files() int { return s.files }

// Tree finishes the folders and returns the name of the whole. When all files
// are in one folder, that folder is the whole.
func (s *Snapshot) Tree() ID {
	d := s.root
	for len(d.files) == 0 && len(d.dirs) == 1 {
		for _, only := range d.dirs {
			d = only
		}
	}
	return s.tree(d)
}

func (s *Snapshot) tree(d *dir) ID {
	type entry struct {
		sort, mode, name string
		id               ID
	}
	entries := make([]entry, 0, len(d.files)+len(d.dirs))
	for name, f := range d.files {
		mode := "100644"
		if f.exec {
			mode = "100755"
		}
		entries = append(entries, entry{name, mode, name, f.id})
	}
	for name, sub := range d.dirs {
		// Git orders a folder as if its name ended in a slash.
		entries = append(entries, entry{name + "/", "40000", name, s.tree(sub)})
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.sort, b.sort) })
	var b bytes.Buffer
	for _, e := range entries {
		raw, _ := hex.DecodeString(string(e.id))
		fmt.Fprintf(&b, "%s %s\x00", e.mode, e.name)
		b.Write(raw)
	}
	return s.put(treeObject, b.Bytes())
}

// Commit adds a commit of tree, in place of an earlier one: the knot might
// refuse a pack for a commit that nothing leads to and whose parent is gone.
func (s *Snapshot) Commit(tree, parent ID, author, message string, at time.Time) ID {
	if n := len(s.order) - 1; n >= 0 && s.objects[s.order[n]].typ == commitObject {
		delete(s.objects, s.order[n])
		s.order = s.order[:n]
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", tree)
	if parent != "" {
		fmt.Fprintf(&b, "parent %s\n", parent)
	}
	fmt.Fprintf(&b, "author %s %d +0000\ncommitter %s %d +0000\n\n%s\n", author, at.Unix(), author, at.Unix(), message)
	return s.put(commitObject, b.Bytes())
}

// writePack writes every object of the snapshot as a version 2 pack.
func (s *Snapshot) writePack(w io.Writer) error {
	h := sha1.New()
	out := io.MultiWriter(w, h)
	head := append([]byte("PACK"), 0, 0, 0, 2)
	if _, err := out.Write(binary.BigEndian.AppendUint32(head, uint32(len(s.order)))); err != nil {
		return err
	}
	for _, id := range s.order {
		o := s.objects[id]
		// The low four bits of the size, then seven at a time.
		c, size := byte(o.typ)<<4|byte(o.size&15), o.size>>4
		var head []byte
		for ; size > 0; size >>= 7 {
			head = append(head, c|0x80)
			c = byte(size & 0x7f)
		}
		if _, err := out.Write(append(head, c)); err != nil {
			return err
		}
		if _, err := out.Write(o.data); err != nil {
			return err
		}
	}
	_, err := w.Write(hash.Hash(h).Sum(nil))
	return err
}

// ---- pkt-line ----

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

const flushPkt = "0000"

// readPkts calls f for each line up to the end of r; flush packets are "".
func readPkts(r io.Reader, f func(line string) error) error {
	var head [4]byte
	for {
		if _, err := io.ReadFull(r, head[:]); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		n, err := strconv.ParseUint(string(head[:]), 16, 16)
		if err != nil || (n > 0 && n < 4) {
			return errors.New("knot: not a Git answer")
		}
		line := make([]byte, max(int(n)-4, 0))
		if _, err := io.ReadFull(r, line); err != nil {
			return err
		}
		if err := f(strings.TrimSuffix(string(line), "\n")); err != nil {
			return err
		}
	}
}

// parseRefs reads the answer to info/refs?service=git-receive-pack.
func parseRefs(r io.Reader) (map[string]ID, error) {
	refs := map[string]ID{}
	err := readPkts(r, func(line string) error {
		if line == "" || strings.HasPrefix(line, "# service=") {
			return nil
		}
		line, _, _ = strings.Cut(line, "\x00") // capabilities
		id, name, ok := strings.Cut(line, " ")
		if !ok {
			return errors.New("knot: not a list of refs")
		}
		if name == "capabilities^{}" || name == ".have" || id == "shallow" {
			return nil
		}
		parsed, err := parseID(id)
		if err != nil {
			return err
		}
		refs[name] = parsed
		return nil
	})
	return refs, err
}

// ErrMissing means that the repository does not have the parent of a pushed
// commit.
var ErrMissing = errors.New("knot: the push builds on a commit that is gone")

// parseReport reads what the server says about a push to ref.
func parseReport(r io.Reader, ref string) error {
	unpacked, updated := false, false
	err := readPkts(r, func(line string) error {
		switch {
		case line == "unpack ok":
			unpacked = true
		case line == "ng "+ref+" missing necessary objects":
			return ErrMissing
		case strings.HasPrefix(line, "unpack "), strings.HasPrefix(line, "ng "):
			return fmt.Errorf("knot: the push was refused: %.200s", line)
		case line == "ok "+ref:
			updated = true
		}
		return nil
	})
	if err == nil && (!unpacked || !updated) {
		err = errors.New("knot: the push was not confirmed")
	}
	return err
}
