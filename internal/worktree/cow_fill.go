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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Populating a registered, empty worktree from clones (cow.go decides when):
// plan what to clone, clone it, reconcile the clones with the target tree,
// vouch for what provably holds Git's bytes, and write the index Git's
// checkout then trusts.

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

// populated is what populate left for Git's checkout.
type populated struct {
	vouched   int
	lastCtime int64 // newest ctime second among vouched clones
}

// populate fills dest from the source checkout and writes the index that
// vouches for the clones it can prove. An error leaves dest for the caller to
// empty.
func (r *Repo) populate(ctx context.Context, dest, destGit string, s prep, phase func(string)) (populated, error) {
	// An include conditioned on the branch or the Git directory, or the
	// caller's own worktree configuration, can make the new worktree's
	// configuration differ from what cloneSetup accepted.
	own, err := readConfig(ctx, dest)
	if err != nil {
		return populated{}, fmt.Errorf("reading the new worktree's configuration: %w", err)
	}
	if !own.same(s.config) {
		return populated{}, errors.New("the new worktree's configuration differs from the caller's")
	}
	if s.srcHead, err = git(ctx, s.src, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return populated{}, fmt.Errorf("reading the source's commit: %w", err)
	}
	lfsconfig, err := blobConfig(ctx, dest, s.commit+":.lfsconfig")
	if err != nil {
		return populated{}, fmt.Errorf("reading the target's .lfsconfig: %w", err)
	}
	s.render = s.config.rendering(filepath.Join(r.common, "lfs", "objects"), lfsconfig)
	var srcTree, dstTree *tree
	var skip map[string]bool
	errs := make([]error, 3)
	var wg sync.WaitGroup
	wg.Go(func() { dstTree, errs[0] = lsTree(ctx, s.src, s.commit) })
	if s.srcHead != s.commit {
		wg.Go(func() { srcTree, errs[1] = lsTree(ctx, s.src, s.srcHead) })
	}
	wg.Go(func() { skip, errs[2] = sourceExclusions(ctx, s.src) })
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return populated{}, fmt.Errorf("reading the trees: %w", err)
	}
	if srcTree == nil {
		srcTree = dstTree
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
	var lfsFiles int
	var convErr error
	wg.Go(func() { conv, lfsFiles, convErr = s.render.classify(ctx, dest, s.commit, all) })
	phase("analyze")
	defer wg.Wait()

	if err := p.clone(s.src, dest); err != nil {
		return populated{}, fmt.Errorf("cloning: %w", err)
	}
	phase(fmt.Sprintf("clone %d dirs %d files", len(p.dirs), len(p.files)))
	present, err := reconcile(dest, dstTree, p, s.umask)
	if err != nil {
		return populated{}, fmt.Errorf("reconciling the clones: %w", err)
	}
	phase("reconcile")
	wg.Wait()
	if convErr != nil {
		return populated{}, fmt.Errorf("reading the target's attributes: %w", convErr)
	}
	// A setting that keeps the store out costs every creation the smudge of
	// each LFS file, seconds in a large repository, and nothing else shows it.
	if lfsFiles > 0 && !s.render.lfs {
		fmt.Fprintf(r.stderr, "gwt: %d LFS files left to Git's smudge, not cloned from the store: %s\n", lfsFiles, s.render.why)
	}
	// A verbatim candidate is the source's blob and still present; an LFS path
	// takes its object from the store wherever it is.
	keep := map[string]bool{}
	for _, path := range present {
		keep[path] = true
	}
	var verbatimPaths, lfsPaths []string
	for i, path := range all {
		switch {
		case conv[i] == lfsSmudge:
			lfsPaths = append(lfsPaths, path)
		case conv[i] == verbatim && keep[path] && srcTree.blobs[path] == dstTree.blobs[path]:
			verbatimPaths = append(verbatimPaths, path)
		}
	}
	entries := verifyVerbatim(dest, dstTree, verbatimPaths, s.umask)
	phase(fmt.Sprintf("verify %d of %d", len(entries), len(verbatimPaths)))
	lfs, err := placeLFS(ctx, dest, dstTree, lfsPaths, s.render, s.umask)
	if err != nil {
		return populated{}, fmt.Errorf("placing LFS objects: %w", err)
	}
	phase(fmt.Sprintf("lfs %d of %d", len(lfs), len(lfsPaths)))
	entries = append(entries, lfs...)
	if err := writeIndex(filepath.Join(destGit, "index"), entries); err != nil {
		return populated{}, fmt.Errorf("writing the index: %w", err)
	}
	var last int64
	for _, e := range entries {
		last = max(last, e.st.Ctim.Sec)
	}
	return populated{vouched: len(entries), lastCtime: last}, nil
}

// sourceExclusions names the source checkout's untracked and ignored paths,
// which are its own and, as whole directories, may be large. Its dirty
// tracked files need no listing: a clone of one fails its hash and Git writes
// it. Nothing here runs a filter in the source, so preparing the clone cannot
// change the repository (a clean filter may store LFS objects).
func sourceExclusions(ctx context.Context, src string) (map[string]bool, error) {
	out, err := git(ctx, src, "--no-optional-locks", "ls-files", "-z", "--others", "--directory")
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for path := range strings.SplitSeq(out, "\x00") {
		if path = strings.TrimSuffix(path, "/"); path != "" {
			skip[path] = true
		}
	}
	return skip, nil
}

// plan is what to clone: directories whole, one call each, and single files
// in directories that hold something the source must keep to itself. No file
// lies under a planned directory.
type plan struct{ dirs, files []string }

// planClones clones a target directory whole when the source has a directory
// there with nothing untracked, ignored or a submodule in it, even where the
// trees differ: reconcile removes what the target lacks and Git rewrites what
// differs, which on planlab 200 commits back took creation from 6.0s to 4.8s
// against matching trees only. Otherwise it descends and clones the files
// whose blob and mode match.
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
// filesystem largely serializes. A failed item is left to Git (cloneSetup's
// probe has shown the volume clones).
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
	for range min(8, max(1, len(items))) {
		wg.Go(func() {
			for path := range work {
				clonePath(filepath.Join(src, path), filepath.Join(dest, path))
			}
		})
	}
	for _, path := range items {
		work <- path
	}
	close(work)
	wg.Wait()
	return nil
}

// provenance is the extended attribute macOS adds to what a process creates;
// see cow.go for why a clone keeps it.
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

// errWrongType is a clone that is not the type the target wants there, such
// as a symlink where a file belongs: it is removed, never followed.
var errWrongType = errors.New("not the type the target wants")

// normalize gives a clone gwt made the permissions and flags a fresh write of
// it would have and, with xattrs set, nothing but provenance among its
// extended attributes. A clone is gwt's own, so this is what Git's write would
// do. Flags go even from a clone Git will overwrite, since an immutable entry
// stops it. Nothing here follows a symlink, and a clone of another type than
// dir says fails with errWrongType before anything changes. It reports
// whether it changed the inode.
func normalize(path string, dir bool, mode uint32, xattrsToo bool) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, err
	}
	want := uint32(unix.S_IFREG)
	if dir {
		want = unix.S_IFDIR
	}
	if uint32(st.Mode)&unix.S_IFMT != want {
		return false, errWrongType
	}
	changed := false
	if fileFlags(&st) != 0 {
		if err := clearFlags(path); err != nil {
			return true, err
		}
		changed = true
	}
	if uint32(st.Mode)&0o7777 != mode {
		if err := setMode(path, mode); err != nil {
			return true, err
		}
		changed = true
	}
	if !xattrsToo {
		return changed, nil
	}
	names, err := xattrs(path)
	if err != nil {
		return changed, err
	}
	for _, name := range names {
		if name != provenance {
			if err := unix.Lremovexattr(path, name); err != nil {
				return true, err
			}
			changed = true
		}
	}
	return changed, nil
}

// fileMode is the mode Git creates a blob of this mode with under the umask.
func fileMode(b blob, umask uint32) uint32 {
	if b.mode == "100755" {
		return 0o777 &^ umask
	}
	return 0o666 &^ umask
}

// reconcile walks each directory cloned whole and removes what the target
// does not have there as a regular file or a directory: files the source
// gained after its untracked paths were listed, where the trees differ the
// source's own files, and whatever stands where the target wants a symlink,
// which Git writes. Directories are normalized as it goes; files after,
// across every CPU, since one directory can hold most of a tree. It returns
// every regular file left, the candidates to vouch for. It runs before Git's
// checkout, so nothing it removes was written by a filter or a hook.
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
				_, err := normalize(path, true, 0o777&^umask, true)
				return err
			case d.IsDir():
				if err := removeTree(path); err != nil {
					return err
				}
				return fs.SkipDir
			case isBlob && regular(b) && d.Type().IsRegular():
				found = append(found, rel)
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
		path := filepath.Join(dest, files[i])
		_, err := normalize(path, false, fileMode(dst.blobs[files[i]], umask), false)
		switch {
		case errors.Is(err, errWrongType):
			// An individually planned file whose source changed type since.
			fileErrs[i] = removeTree(path)
		case err != nil && !os.IsNotExist(err):
			fileErrs[i] = err
		}
	})
	return files, errors.Join(fileErrs...)
}

// removeTree removes path, first clearing flags and making directories
// writable where that is what stops it: a clone of an immutable entry or a
// read-only directory cannot otherwise go. It follows no symlink.
func removeTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			clearFlags(p)
			if d.IsDir() {
				setMode(p, 0o700)
			}
		}
		return nil
	})
	return os.RemoveAll(path)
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

// conversion is how Git's checkout turns a path's blob into its file.
type conversion int

const (
	other     conversion = iota // anything gwt cannot reproduce: left to Git
	verbatim                    // the blob's bytes, unchanged
	lfsSmudge                   // the Git LFS object the pointer blob names
)

// classify runs `git check-attr --source` over the paths in parallel shards:
// one process over planlab's 62k paths took 0.76s, eight took 0.32s. Paths
// arrive sorted, so a shard's paths share directories and Git's attribute
// stack stays warm. It also counts the paths under Git LFS's filter.
func (r rendering) classify(ctx context.Context, dest, commit string, paths []string) ([]conversion, int, error) {
	conv := make([]conversion, len(paths))
	index := make(map[string]int, len(paths))
	for i, p := range paths {
		index[p] = i
	}
	lfsFiles := 0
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
				conv[i] = r.decide(path, a)
				if a["filter"] == "lfs" {
					lfsFiles++
				}
			}
		}
	})
	if err := errors.Join(errs...); err != nil {
		return nil, 0, err
	}
	return conv, lfsFiles, nil
}

// decide is one path's conversion from its attributes. Under the
// configuration cloneSetup accepts, Git's checkout writes text as LF unless
// the eol attribute asks for CRLF, so whatever text and the legacy crlf say,
// eol=crlf alone can change bytes. It is left to Git outright: Git ignores it
// for a binary path, but check-attr prints `-text` and the string
// `text=unset` alike, and only the first is binary. Values are Git's:
// "unspecified", "set", "unset", or a string.
//
// An LFS path a fetch exclusion could match is left to Git, whose smudge
// decides between the object and its pointer.
func (r rendering) decide(path string, a map[string]string) conversion {
	on := func(k string) bool { return a[k] != "unspecified" && a[k] != "unset" }
	switch {
	case on("ident"), on("working-tree-encoding"), a["eol"] == "crlf":
		return other
	case !on("filter"):
		return verbatim
	case a["filter"] == "lfs" && r.lfs && !r.excluded(path):
		return lfsSmudge
	}
	return other
}

// blobConfig reads the configuration file a revision holds at rev (such as
// <commit>:.lfsconfig), each key with its values in order, or nil when the
// revision holds no such file.
func blobConfig(ctx context.Context, dir, rev string) (map[string][]string, error) {
	if _, err := git(ctx, dir, "cat-file", "-e", rev); err != nil {
		return nil, nil
	}
	out, err := git(ctx, dir, "config", "--blob", rev, "--list", "-z")
	if err != nil {
		return nil, err
	}
	cfg := map[string][]string{}
	for rec := range strings.SplitSeq(out, "\x00") {
		if rec == "" {
			continue
		}
		key, value, _ := strings.Cut(rec, "\n")
		cfg[key] = append(cfg[key], value)
	}
	return cfg, nil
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
		if unix.Lstat(full, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != b.size {
			return
		}
		id, _ := hex.DecodeString(b.id)
		sum, err := digest(full, len(id), fmt.Sprintf("blob %d\x00", b.size), b.size, buf)
		if err != nil || !bytes.Equal(sum, id) {
			return
		}
		changed, err := normalize(full, false, fileMode(b, umask), true)
		if err != nil || changed && unix.Lstat(full, &st) != nil {
			return
		}
		mode, _ := strconv.ParseUint(b.mode, 8, 32)
		entries[i] = entry{path: path, mode: uint32(mode), id: id, st: st}
	})
	return slices.DeleteFunc(entries, func(e entry) bool { return e.path == "" })
}

// placeLFS puts, at each path Git LFS would smudge, a clone of the object its
// pointer names from the local store: the bytes the smudge would copy out of
// that same file, whatever the source checkout holds there. An object that is
// missing, of another size than the pointer says, not a regular file, or
// that cannot be read (clonefile refuses it) is left to the smudge, which then
// fails or fetches as it would in a plain checkout.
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
		var ost unix.Stat_t
		if unix.Lstat(object, &ost) != nil || ost.Mode&unix.S_IFMT != unix.S_IFREG || ost.Size != ptr.size {
			return
		}
		full := filepath.Join(dest, path)
		if err := removeTree(full); err != nil && !os.IsNotExist(err) {
			return
		}
		if os.MkdirAll(filepath.Dir(full), 0o777) != nil || clonePath(object, full) != nil {
			return
		}
		if _, err := normalize(full, false, fileMode(b, umask), true); err != nil {
			removeTree(full)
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

// maxPointer is the largest blob Git LFS reads as a pointer; a larger blob
// under an LFS rule is content committed before the rule, left to Git, and
// never read here.
const maxPointer = 1024

// lfsPointers reads the pointer blob at each path.
func lfsPointers(ctx context.Context, dest string, dst *tree, paths []string) (map[string]pointer, error) {
	var ids []string
	seen := map[string]bool{}
	for _, path := range paths {
		if b := dst.blobs[path]; b.size <= maxPointer && !seen[b.id] {
			seen[b.id] = true
			ids = append(ids, b.id)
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
