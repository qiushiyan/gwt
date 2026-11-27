package worktree

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Copy-on-write population of a new checkout. Where the volume clones files
// (APFS), the source checkout's directories and files that hold the target
// commit's tracked contents are cloned into the new checkout, so the two share
// disk blocks until either side writes. A clone stands in for Git's own write
// only where gwt can prove it holds what Git would have written: the target
// commit's attributes and the repository's configuration say Git writes the
// blob unchanged and the clone hashes to it, or say Git LFS's own smudge
// writes the object, which is then cloned from the local LFS store itself.
// Each clone is given the mode, flags and extended attributes of a file this
// process creates. Everything else, and everything when anything goes wrong,
// is left to the checkout `git worktree add` itself runs, which runs last in
// every case, in the same environment, and alone decides success.
//
// The source checkout's index is never trusted: Git does not rewrite a file
// when only its attributes change, so a file Git calls clean there can hold
// bytes a fresh checkout would not.
//
// Two differences from Git's own write are deliberate, since both describe
// where the bytes came from rather than what they are: a clone keeps the
// source's modification time, and macOS's provenance mark (which no process
// can set or remove, and which a plain checkout takes from whichever process
// ran it).

// cloneMinFiles is the smallest checkout, in the main checkout's index
// entries, that creation clones. Below it plain Git is the quicker and the
// disk at stake is small: planlab's 62k-file checkout takes Git 4-6s, about
// 0.08ms a file, so a 10,000-file one takes under the second a clone-made
// worktree may wait out (finishCheckout), and writes tens of MB. Every other
// repository on the maintainer's machines is under 1,100 files.
var cloneMinFiles = 10_000

// indexEntries is the entry count in the main checkout's index header, or 0
// when it cannot be read (a bare main, a missing index).
func (r *Repo) indexEntries() int {
	f, err := os.Open(filepath.Join(r.common, "index"))
	if err != nil {
		return 0
	}
	defer f.Close()
	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:4]) != "DIRC" {
		return 0
	}
	return int(binary.BigEndian.Uint32(header[8:]))
}

// errCloneUnsupported means populating is moot here: the volume cannot clone,
// or the repository has a shape or configuration cloning does not handle.
var errCloneUnsupported = errors.New("cloning unsupported here")

type blob struct {
	mode, id string
	size     int64
}

// tree is a commit's recursive listing: blobs, subtrees by id, submodules.
type tree struct {
	blobs map[string]blob
	trees map[string]string
	links map[string]bool
}

func lsTree(ctx context.Context, dir, commit string) (*tree, error) {
	out, err := git(ctx, dir, "ls-tree", "-r", "-t", "-l", "-z", "--end-of-options", commit)
	if err != nil {
		return nil, err
	}
	t := &tree{blobs: map[string]blob{}, trees: map[string]string{}, links: map[string]bool{}}
	for rec := range strings.SplitSeq(out, "\x00") {
		head, path, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(head)
		if !ok || len(fields) != 4 {
			continue
		}
		switch fields[1] {
		case "blob":
			size, _ := strconv.ParseInt(fields[3], 10, 64)
			t.blobs[path] = blob{mode: fields[0], id: fields[2], size: size}
		case "tree":
			t.trees[path] = fields[2]
		case "commit":
			t.links[path] = true
		}
	}
	return t, nil
}

func regular(b blob) bool { return b.mode == "100644" || b.mode == "100755" }

// plan is what to clone: directories whole, one call each, and single files
// in directories that hold something the source must keep to itself. No file
// lies under a planned directory.
type plan struct{ dirs, files []string }

// planClones clones a target directory whole when the source has a directory
// there with nothing in it that is the source's own (dirt, untracked or
// ignored paths, submodules), even where the trees differ: reconcile removes
// what the target lacks and Git rewrites what differs, which on planlab 200
// commits back took creation from 6.0s to 4.8s against matching trees only.
// Otherwise it descends and clones the files whose blob and mode match.
func planClones(src, dst *tree, skip map[string]bool) plan {
	for path := range src.links {
		skip[path] = true
	}
	for path := range dst.links {
		skip[path] = true
	}
	tainted := map[string]bool{}
	for path := range skip {
		for d := filepath.Dir(path); d != "." && !tainted[d]; d = filepath.Dir(d) {
			tainted[d] = true
		}
	}
	children := map[string][]string{}
	for path := range dst.trees {
		children[filepath.Dir(path)] = append(children[filepath.Dir(path)], path)
	}
	for path := range dst.blobs {
		children[filepath.Dir(path)] = append(children[filepath.Dir(path)], path)
	}
	var p plan
	var walk func(string)
	walk = func(dir string) {
		for _, c := range children[dir] {
			if _, isTree := dst.trees[c]; isTree {
				_, ok := src.trees[c]
				switch {
				case !ok:
				case !skip[c] && !tainted[c]:
					p.dirs = append(p.dirs, c)
				default:
					walk(c)
				}
				continue
			}
			b := dst.blobs[c]
			if regular(b) && !skip[c] && src.blobs[c] == b {
				p.files = append(p.files, c)
			}
		}
	}
	walk(".")
	return p
}

// clone carries out the plan with a few workers: cloning is metadata work the
// filesystem largely serializes. A single failed item is left to the
// checkout; a volume that cannot clone stops the whole plan.
func (p plan) clone(src, dest string) error {
	for _, group := range [][]string{p.dirs, p.files} {
		for _, path := range group {
			if err := os.MkdirAll(filepath.Join(dest, filepath.Dir(path)), 0o777); err != nil {
				return err
			}
		}
	}
	items := append(slices.Clone(p.dirs), p.files...)
	work := make(chan string)
	var wg sync.WaitGroup
	var stopped atomic.Bool
	for range min(8, max(1, len(items))) {
		wg.Go(func() {
			for path := range work {
				err := clonePath(filepath.Join(src, path), filepath.Join(dest, path))
				if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
					stopped.Store(true)
				}
			}
		})
	}
	for _, path := range items {
		if stopped.Load() {
			break
		}
		work <- path
	}
	close(work)
	wg.Wait()
	if stopped.Load() {
		return errCloneUnsupported
	}
	return nil
}

// probeUmask creates a directory and a file in dest and reads them back: the
// umask Git's writes get. A clone cannot take an access control list it would
// inherit from above the checkout, as a fresh write does, so one there makes
// cloning unsupported.
func probeUmask(ctx context.Context, dest string) (uint32, error) {
	dir := filepath.Join(dest, fmt.Sprintf(".gwt-probe-%d", os.Getpid()))
	if err := os.Mkdir(dir, 0o777); err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "f")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return 0, err
	}
	f.Close()
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return 0, err
	}
	out, err := exec.CommandContext(ctx, "ls", "-lde", dir, file).Output()
	if err != nil {
		return 0, err
	}
	if aclEntry.Match(out) {
		return 0, errCloneUnsupported
	}
	return 0o777 &^ (uint32(st.Mode) & 0o777), nil
}

// aclEntry is a line `ls -le` prints for an access control entry.
var aclEntry = regexp.MustCompile(`(?m)^ \d+: `)

// provenance is the extended attribute macOS adds to what a process creates;
// see the package comment for why a clone keeps it.
const provenance = "com.apple.provenance"

func xattrs(path string) ([]string, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Llistxattr(path, buf)
		if errors.Is(err, unix.ERANGE) {
			buf = make([]byte, len(buf)*4)
			continue
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for name := range strings.SplitSeq(string(buf[:n]), "\x00") {
			if name != "" {
				names = append(names, name)
			}
		}
		return names, nil
	}
}

// normalize gives a clone gwt made the permissions and flags a fresh write
// of it would have, and with xattrs set, nothing but provenance among its
// extended attributes. A clone is gwt's own, so this is what Git's write
// would do; flags must go even from a clone Git will overwrite, since an
// immutable file stops it.
func normalize(path string, mode uint32, xattrsToo bool) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if fileFlags(&st) != 0 {
		if err := clearFlags(path); err != nil {
			return err
		}
	}
	if uint32(st.Mode)&0o7777 != mode {
		if err := unix.Chmod(path, mode); err != nil {
			return err
		}
	}
	if !xattrsToo {
		return nil
	}
	names, err := xattrs(path)
	if err != nil {
		return err
	}
	for _, name := range names {
		if name != provenance {
			if err := unix.Removexattr(path, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// fileMode is the mode Git creates a blob of this mode with under the umask.
func fileMode(b blob, umask uint32) uint32 {
	if b.mode == "100755" {
		return 0o777 &^ umask
	}
	return 0o666 &^ umask
}

// reconcile walks each directory cloned whole and removes what the target
// does not have there, or has as another type: files the source gained after
// its untracked paths were listed, and, where the trees differ, the source's
// own files. Directories are normalized as it goes; files after, across every
// CPU, since one directory can hold most of a tree. It returns every regular
// file left, the candidates to vouch for. It runs before Git's checkout, so
// nothing it removes was written by a filter or a hook.
func reconcile(dest string, dst *tree, p plan, umask uint32) ([]string, error) {
	files := slices.Clone(p.files)
	var mu sync.Mutex
	var errs []error
	parallel(len(p.dirs), func(i int) {
		var found []string
		err := filepath.WalkDir(filepath.Join(dest, p.dirs[i]), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dest, path)
			_, isTree := dst.trees[rel]
			b, isBlob := dst.blobs[rel]
			switch {
			case d.IsDir() && isTree:
				return normalize(path, 0o777&^umask, true)
			case d.IsDir():
				if err := removeTree(path); err != nil {
					return err
				}
				return fs.SkipDir
			case isBlob && d.Type().IsRegular() && regular(b):
				found = append(found, rel)
				return nil
			case isBlob && !regular(b):
				// Symlinks are Git's to write; it overwrites what is not in the index.
				return nil
			}
			// A file: SkipDir here would skip its remaining siblings.
			return removeTree(path)
		})
		mu.Lock()
		defer mu.Unlock()
		files = append(files, found...)
		if err != nil {
			errs = append(errs, err)
		}
	})
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	fileErrs := make([]error, len(files))
	parallel(len(files), func(i int) {
		err := normalize(filepath.Join(dest, files[i]), fileMode(dst.blobs[files[i]], umask), false)
		if err != nil && !os.IsNotExist(err) {
			fileErrs[i] = err
		}
	})
	return files, errors.Join(fileErrs...)
}

// removeTree removes path, first clearing flags and making directories
// writable where that is what stops it: a clone of an immutable file or a
// read-only directory cannot otherwise go.
func removeTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			clearFlags(p)
			if d.IsDir() {
				os.Chmod(p, 0o700)
			}
		}
		return nil
	})
	return os.RemoveAll(path)
}

// conversion is how Git's checkout turns a path's blob into its file.
type conversion int

const (
	other     conversion = iota // anything gwt cannot reproduce: left to Git
	verbatim                    // the blob's bytes, unchanged
	lfsSmudge                   // the Git LFS object the pointer blob names
)

// rendering is what decides conversions beyond the attributes: whether Git
// LFS's own smudge runs, and where its objects live.
type rendering struct {
	lfs     bool
	objects string // the local LFS object store
}

// checkoutConfig reads the configuration cloning depends on, and refuses
// (errCloneUnsupported) the shapes it does not reproduce:
//   - core.autocrlf true or core.eol crlf, which turn text into CRLF by
//     configuration rather than by an attribute check-attr shows;
//   - core.trustctime false or core.checkStat minimal, under which Git sees an
//     edit only through the mtime, and a clone keeps an old one;
//   - a filter driver named set, unset or unspecified, which check-attr
//     prints the same as those states;
//   - replace refs, which make Git write another blob than the tree names.
//
// Values are read as Git reads them, case, spelling and a bare key included.
func checkoutConfig(ctx context.Context, dest, common string, dst *tree) (rendering, error) {
	get := func(key string) (string, bool) {
		v, err := git(ctx, dest, "config", "--get", key)
		return v, err == nil
	}
	val := func(key string) string { v, _ := get(key); return v }
	boolean := func(key, def string) (string, error) {
		return git(ctx, dest, "config", "--type=bool", "--default="+def, "--get", key)
	}
	if v, set := get("core.autocrlf"); set && !strings.EqualFold(v, "input") {
		if b, err := boolean("core.autocrlf", "false"); err != nil || b != "false" {
			return rendering{}, errCloneUnsupported
		}
	}
	if strings.EqualFold(val("core.eol"), "crlf") {
		return rendering{}, errCloneUnsupported
	}
	if b, err := boolean("core.trustctime", "true"); err != nil || b == "false" {
		return rendering{}, errCloneUnsupported
	}
	if strings.EqualFold(val("core.checkStat"), "minimal") {
		return rendering{}, errCloneUnsupported
	}
	if names, _ := git(ctx, dest, "config", "--get-regexp", `^filter\.(set|unset|unspecified)\.`); names != "" {
		return rendering{}, errCloneUnsupported
	}
	if refs, _ := git(ctx, dest, "for-each-ref", "--count=1", "--format=%(refname)", "refs/replace/"); refs != "" {
		return rendering{}, errCloneUnsupported
	}
	// The LFS smudge counts only as `git lfs install` writes it, unskipped, with
	// no fetch filter, no relocated store and no .lfsconfig in the target, and
	// with git-lfs at hand to run it.
	process, smudge := val("filter.lfs.process"), val("filter.lfs.smudge")
	skip := os.Getenv("GIT_LFS_SKIP_SMUDGE")
	_, lookErr := exec.LookPath("git-lfs")
	_, lfsconfig := dst.blobs[".lfsconfig"]
	lfs := (process == "git-lfs filter-process" || process == "" && smudge == "git-lfs smudge -- %f") &&
		(skip == "" || skip == "0" || strings.EqualFold(skip, "false")) &&
		val("lfs.fetchinclude") == "" && val("lfs.fetchexclude") == "" && val("lfs.storage") == "" &&
		!lfsconfig && lookErr == nil
	return rendering{lfs: lfs, objects: filepath.Join(common, "lfs", "objects")}, nil
}

// classify runs `git check-attr --source` over the paths in parallel shards:
// one process over planlab's 62k paths took 0.76s, eight took 0.32s. Paths
// arrive sorted, so a shard's paths share directories and Git's attribute
// stack stays warm.
func (r rendering) classify(ctx context.Context, dest, commit string, paths []string) ([]conversion, error) {
	conv := make([]conversion, len(paths))
	index := make(map[string]int, len(paths))
	for i, p := range paths {
		index[p] = i
	}
	shards := min(8, max(1, len(paths)/2000))
	size := (len(paths) + shards - 1) / shards
	errs := make([]error, shards)
	var mu sync.Mutex
	parallel(shards, func(s int) {
		part := paths[min(s*size, len(paths)):min((s+1)*size, len(paths))]
		if len(part) == 0 {
			return
		}
		in := []byte(strings.Join(part, "\x00") + "\x00")
		out, err := gitInput(ctx, dest, in, "check-attr", "-z", "--stdin", "--source", commit,
			"filter", "text", "eol", "crlf", "ident", "working-tree-encoding")
		if err != nil {
			errs[s] = err
			return
		}
		attrs := map[string]map[string]string{}
		f := strings.Split(string(out), "\x00")
		for j := 0; j+2 < len(f); j += 3 {
			if attrs[f[j]] == nil {
				attrs[f[j]] = map[string]string{}
			}
			attrs[f[j]][f[j+1]] = f[j+2]
		}
		mu.Lock()
		defer mu.Unlock()
		for path, a := range attrs {
			if i, ok := index[path]; ok {
				conv[i] = r.decide(a)
			}
		}
	})
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return conv, nil
}

// decide is one path's conversion from its attributes. Under the
// configuration checkoutConfig accepts, Git's checkout writes text as LF
// unless the eol attribute asks for CRLF, so whatever text and the legacy
// crlf say, eol=crlf alone can change bytes. It is left to Git outright: Git
// ignores it for a binary path, but check-attr prints `-text` and the string
// `text=unset` alike, and only the first is binary. Values are Git's:
// "unspecified", "set", "unset", or a string.
func (r rendering) decide(a map[string]string) conversion {
	on := func(k string) bool { return a[k] != "unspecified" && a[k] != "unset" }
	switch {
	case on("ident"), on("working-tree-encoding"), a["eol"] == "crlf":
		return other
	case !on("filter"):
		return verbatim
	case a["filter"] == "lfs" && r.lfs:
		return lfsSmudge
	}
	return other
}

// entry is one index entry this file vouches for.
type entry struct {
	path string
	mode uint32
	id   []byte
	st   unix.Stat_t
}

// verifyVerbatim returns an entry for each verbatim candidate whose clone
// hashes to its blob, its extended attributes normalized; reconcile gave
// every clone its mode and flags.
func verifyVerbatim(dest string, dst *tree, paths []string, umask uint32) []entry {
	entries := make([]entry, len(paths))
	hashing(len(paths), func(i int, buf []byte) {
		path, b := paths[i], dst.blobs[paths[i]]
		var st unix.Stat_t
		full := filepath.Join(dest, path)
		if unix.Lstat(full, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != b.size {
			return
		}
		id, _ := hex.DecodeString(b.id)
		sum, err := digest(full, len(id), fmt.Sprintf("blob %d\x00", b.size), b.size, buf)
		if err != nil || !bytes.Equal(sum, id) {
			return
		}
		if normalize(full, fileMode(b, umask), true) != nil || unix.Lstat(full, &st) != nil {
			return
		}
		mode, _ := strconv.ParseUint(b.mode, 8, 32)
		entries[i] = entry{path: path, mode: uint32(mode), id: id, st: st}
	})
	return slices.DeleteFunc(entries, func(e entry) bool { return e.path == "" })
}

// placeLFS puts, at each path Git LFS would smudge, a clone of the object its
// pointer names from the local store: the bytes the smudge would copy out of
// that same file, whatever the source checkout holds there. An object the
// smudge could not read, or of another size than the pointer says, is left to
// the smudge, which then fails or fetches as it would in a plain checkout.
func placeLFS(ctx context.Context, dest string, dst *tree, paths []string, r rendering, umask uint32) ([]entry, error) {
	pointers, err := lfsPointers(ctx, dest, dst, paths)
	if err != nil {
		return nil, err
	}
	entries := make([]entry, len(paths))
	parallel(len(paths), func(i int) {
		path, b := paths[i], dst.blobs[paths[i]]
		ptr, ok := pointers[b.id]
		if !ok {
			return
		}
		object := filepath.Join(r.objects, ptr.oid[0:2], ptr.oid[2:4], ptr.oid)
		f, err := os.Open(object)
		if err != nil {
			return
		}
		info, err := f.Stat()
		f.Close()
		if err != nil || !info.Mode().IsRegular() || info.Size() != ptr.size {
			return
		}
		full := filepath.Join(dest, path)
		if err := removeTree(full); err != nil && !os.IsNotExist(err) {
			return
		}
		if os.MkdirAll(filepath.Dir(full), 0o777) != nil || clonePath(object, full) != nil {
			return
		}
		if normalize(full, fileMode(b, umask), true) != nil {
			return
		}
		var st unix.Stat_t
		if unix.Lstat(full, &st) != nil || st.Size != ptr.size {
			return
		}
		id, _ := hex.DecodeString(b.id)
		mode, _ := strconv.ParseUint(b.mode, 8, 32)
		entries[i] = entry{path: path, mode: uint32(mode), id: id, st: st}
	})
	return slices.DeleteFunc(entries, func(e entry) bool { return e.path == "" }), nil
}

type pointer struct {
	oid  string
	size int64
}

// lfsPointers reads the pointer blob at each path.
func lfsPointers(ctx context.Context, dest string, dst *tree, paths []string) (map[string]pointer, error) {
	var ids []string
	seen := map[string]bool{}
	for _, path := range paths {
		if id := dst.blobs[path].id; !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	pointers := map[string]pointer{}
	if len(ids) == 0 {
		return pointers, nil
	}
	out, err := gitInput(ctx, dest, []byte(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(bytes.NewReader(out))
	for range ids {
		header, err := r.ReadString('\n')
		f := strings.Fields(header)
		if err != nil || len(f) != 3 {
			return nil, fmt.Errorf("cat-file: unexpected header %q", header)
		}
		n, _ := strconv.Atoi(f[2])
		body := make([]byte, n+1)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		if oid, size := parsePointer(body[:n]); oid != "" {
			pointers[f[0]] = pointer{oid, size}
		}
	}
	return pointers, nil
}

// parsePointer reads a Git LFS v1 pointer, or returns no oid for anything
// else, including a pointer with extensions, whose smudge is not the object.
func parsePointer(b []byte) (oid string, size int64) {
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "version https://git-lfs.github.com/spec/v1" {
		return "", 0
	}
	oid, ok := strings.CutPrefix(lines[1], "oid sha256:")
	sizeText, sizeOK := strings.CutPrefix(lines[2], "size ")
	n, err := strconv.ParseInt(sizeText, 10, 64)
	if _, hexErr := hex.DecodeString(oid); !ok || !sizeOK || len(oid) != 64 || hexErr != nil || err != nil {
		return "", 0
	}
	return oid, n
}

var buffers = sync.Pool{New: func() any { b := make([]byte, 128<<10); return &b }}

// hashing runs fn over 0..n-1 with list.go's parallel and a pooled read buffer.
func hashing(n int, fn func(i int, buf []byte)) {
	parallel(n, func(i int) {
		b := buffers.Get().(*[]byte)
		defer buffers.Put(b)
		fn(i, *b)
	})
}

// digest hashes header, then the file's size bytes: a Git object id.
func digest(path string, idLen int, header string, size int64, buf []byte) ([]byte, error) {
	var h hash.Hash
	switch idLen {
	case sha1.Size:
		h = sha1.New()
	case sha256.Size:
		h = sha256.New()
	default:
		return nil, fmt.Errorf("object id length %d", idLen)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	io.WriteString(h, header)
	if n, err := io.CopyBuffer(h, f, buf); err != nil || n != size {
		return nil, fmt.Errorf("%s: read %d of %d bytes: %v", path, n, size, err)
	}
	return h.Sum(nil), nil
}

// writeIndex writes a version 2 index holding only the vouched entries,
// through index.lock as Git does. Git's checkout keeps an entry whose stat
// still matches and writes every path the index lacks.
func writeIndex(path string, entries []entry) error {
	if len(entries) == 0 {
		return nil
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.path, b.path) })
	var sum hash.Hash = sha1.New()
	if len(entries[0].id) == sha256.Size {
		sum = sha256.New()
	}
	var buf bytes.Buffer
	buf.WriteString("DIRC")
	be := func(v ...uint32) {
		for _, x := range v {
			_ = binary.Write(&buf, binary.BigEndian, x)
		}
	}
	be(2, uint32(len(entries)))
	for _, e := range entries {
		start := buf.Len()
		st := e.st
		be(uint32(st.Ctim.Sec), uint32(st.Ctim.Nsec), uint32(st.Mtim.Sec), uint32(st.Mtim.Nsec),
			uint32(st.Dev), uint32(st.Ino), e.mode, st.Uid, st.Gid, uint32(st.Size))
		buf.Write(e.id)
		_ = binary.Write(&buf, binary.BigEndian, uint16(min(len(e.path), 0xFFF)))
		buf.WriteString(e.path)
		buf.WriteByte(0)
		for (buf.Len()-start)%8 != 0 {
			buf.WriteByte(0)
		}
	}
	sum.Write(buf.Bytes())
	buf.Write(sum.Sum(nil))
	lock := path + ".lock"
	f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	_, err = f.Write(buf.Bytes())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(lock, path)
	}
	if err != nil {
		os.Remove(lock)
	}
	return err
}

// populated is what populate left for finishCheckout.
type populated struct {
	vouched   int
	lastCtime int64 // newest ctime second among vouched clones
}

// source is the checkout to clone from: the caller's own when it is a linked
// worktree already at the commit (gwt's default base is the caller's HEAD),
// else the main checkout.
func (r *Repo) source(ctx context.Context, commit string) string {
	top, err := git(ctx, r.dir, "rev-parse", "--show-toplevel")
	if err != nil || top == r.main {
		return r.main
	}
	if head, err := git(ctx, top, "rev-parse", "--verify", "HEAD^{commit}"); err == nil && head == commit {
		return top
	}
	return r.main
}

// populate fills dest, which `git worktree add --no-checkout` registered at
// commit, from a source checkout, and writes the index that vouches for the
// clones it can prove. On an error after cloning began, dest is emptied again
// (its .git aside), so Git's checkout starts from what plain creation sees;
// if even that fails, creation fails as a checkout would.
func (r *Repo) populate(ctx context.Context, dest, destGit, commit string, phase func(string)) (populated, error) {
	if !cloneSupported {
		return populated{}, errCloneUnsupported
	}
	src := r.source(ctx, commit)
	if inside, _ := git(ctx, src, "rev-parse", "--is-inside-work-tree"); inside != "true" {
		return populated{}, errCloneUnsupported // a bare main
	}
	for _, dir := range []string{src, dest} {
		if sparse, _ := git(ctx, dir, "config", "--bool", "core.sparseCheckout"); sparse == "true" {
			return populated{}, errCloneUnsupported
		}
	}
	if _, err := os.Lstat(filepath.Join(destGit, "info", "sparse-checkout")); err == nil {
		return populated{}, errCloneUnsupported
	}
	srcHead, err := git(ctx, src, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return populated{}, err
	}

	var srcTree, dstTree *tree
	var skip map[string]bool
	errs := make([]error, 3)
	var wg sync.WaitGroup
	wg.Go(func() { dstTree, errs[0] = lsTree(ctx, src, commit) })
	if srcHead != commit {
		wg.Go(func() { srcTree, errs[1] = lsTree(ctx, src, srcHead) })
	}
	wg.Go(func() { skip, errs[2] = sourceExclusions(ctx, src) })
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return populated{}, err
	}
	if srcTree == nil {
		srcTree = dstTree
	}
	ren, err := checkoutConfig(ctx, dest, r.common, dstTree)
	if err != nil {
		return populated{}, err
	}
	umask, err := probeUmask(ctx, dest)
	if err != nil {
		return populated{}, err
	}
	p := planClones(srcTree, dstTree, skip)

	// The attributes do not depend on the clones, so they are read meanwhile.
	var all []string
	for path, b := range dstTree.blobs {
		if regular(b) {
			all = append(all, path)
		}
	}
	slices.Sort(all)
	var conv []conversion
	var convErr error
	wg.Go(func() { conv, convErr = ren.classify(ctx, dest, commit, all) })
	phase("analyze")

	result, err := func() (populated, error) {
		if err := p.clone(src, dest); err != nil {
			return populated{}, err
		}
		phase(fmt.Sprintf("clone %d dirs %d files", len(p.dirs), len(p.files)))
		present, err := reconcile(dest, dstTree, p, umask)
		if err != nil {
			return populated{}, err
		}
		phase("reconcile")
		wg.Wait()
		if convErr != nil {
			return populated{}, convErr
		}
		// A verbatim candidate is unchanged from the source and still present;
		// an LFS path takes its object from the store wherever it is.
		keep := map[string]bool{}
		for _, path := range present {
			keep[path] = true
		}
		var verbatimPaths, lfsPaths []string
		for i, path := range all {
			switch {
			case conv[i] == lfsSmudge:
				lfsPaths = append(lfsPaths, path)
			case conv[i] == verbatim && keep[path] && srcTree.blobs[path] == dstTree.blobs[path] && !skip[path]:
				verbatimPaths = append(verbatimPaths, path)
			}
		}
		entries := verifyVerbatim(dest, dstTree, verbatimPaths, umask)
		phase(fmt.Sprintf("verify %d of %d", len(entries), len(verbatimPaths)))
		lfs, err := placeLFS(ctx, dest, dstTree, lfsPaths, ren, umask)
		if err != nil {
			return populated{}, err
		}
		phase(fmt.Sprintf("lfs %d of %d", len(lfs), len(lfsPaths)))
		entries = append(entries, lfs...)
		if err := writeIndex(filepath.Join(destGit, "index"), entries); err != nil {
			return populated{}, err
		}
		var last int64
		for _, e := range entries {
			last = max(last, e.st.Ctim.Sec)
		}
		return populated{vouched: len(entries), lastCtime: last}, nil
	}()
	if err != nil {
		wg.Wait()
		if cerr := emptyCheckout(dest, destGit); cerr != nil {
			return populated{}, checkoutFailed{errors.Join(err, cerr)}
		}
	}
	return result, err
}

// emptyCheckout removes everything in dest but its .git file, and any index
// populate wrote, so Git's checkout writes the whole tree as plain creation does.
func emptyCheckout(dest, destGit string) error {
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".git" {
			if err := removeTree(filepath.Join(dest, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(filepath.Join(destGit, "index")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// sourceExclusions names the source checkout's paths a clone must not carry:
// tracked files that differ from HEAD, and untracked or ignored paths, which
// belong to that checkout alone. Untracked directories come back whole.
func sourceExclusions(ctx context.Context, src string) (map[string]bool, error) {
	skip := map[string]bool{}
	for _, args := range [][]string{
		{"--no-optional-locks", "diff-index", "-z", "--name-only", "HEAD"},
		{"--no-optional-locks", "ls-files", "-z", "--others", "--directory"},
	} {
		out, err := git(ctx, src, args...)
		if err != nil {
			return nil, err
		}
		for path := range strings.SplitSeq(out, "\x00") {
			if path = strings.TrimSuffix(path, "/"); path != "" {
				skip[path] = true
			}
		}
	}
	return skip, nil
}

// checkoutFailed is a failure of Git's checkout itself, or of emptying the
// checkout for it, after which creation removes the worktree as plain
// `git worktree add` does; a failing post-checkout hook leaves it, as Git does.
type checkoutFailed struct{ err error }

func (c checkoutFailed) Error() string { return c.err.Error() }
func (c checkoutFailed) Unwrap() error { return c.err }

// finishCheckout runs the checkout `git worktree add` runs in a new worktree,
// `git reset --hard --no-recurse-submodules` with its GIT_DIR and
// GIT_WORK_TREE, once: Git writes what the clones left, with its filters,
// index and reference hooks and logs, and its result is creation's result.
// Then post-checkout runs with the arguments `git worktree add` gives it.
// The -c is plain creation's (parallelCheckout), so Git's children see the
// same configuration.
// Before that hook it waits out the second the newest vouched clone changed
// in: Apple's Git compares ctime in whole seconds and a clone keeps the
// source's mtime, so an edit within that second that kept the mtime and size
// would go unseen.
func (r *Repo) finishCheckout(ctx context.Context, dest, destGit, commit string, p populated) error {
	env := []string{"GIT_DIR=" + destGit, "GIT_WORK_TREE=" + dest}
	args := append(r.parallelCheckout(ctx), "reset", "--hard", "--no-recurse-submodules")
	if _, err := gitEnv(ctx, dest, env, args...); err != nil {
		return checkoutFailed{err}
	}
	for p.vouched > 0 && time.Now().Unix() <= p.lastCtime {
		time.Sleep(time.Until(time.Unix(p.lastCtime+1, 0)))
	}
	// One difference stays: `git hook run` exports GIT_DIR, here the new
	// worktree's, where `git worktree add` unsets it for this hook.
	zero := strings.Repeat("0", len(commit))
	hook := append(r.parallelCheckout(ctx), "hook", "run", "--ignore-missing", "post-checkout", "--", zero, commit, "1")
	_, err := git(ctx, dest, hook...)
	return err
}

// cloneTrace, when set, receives each step's name and time: what the tests
// read to see which path creation took and what it vouched for.
var cloneTrace io.Writer

func phases() func(string) {
	if cloneTrace == nil {
		return func(string) {}
	}
	last := time.Now()
	return func(name string) {
		fmt.Fprintf(cloneTrace, "gwt: cow: %-28s %v\n", name, time.Since(last).Round(time.Millisecond))
		last = time.Now()
	}
}
