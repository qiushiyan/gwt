package worktree

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// parallel runs fn(0..n-1) on at most one worker per CPU. Every probe is a Git
// process; launching all of them at once made 25 status scans contend for
// the same disk and index reads.
func parallel(n int, fn func(i int)) {
	workers := min(n, runtime.NumCPU())
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				fn(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

type Worktree struct {
	Path     string `json:"path"`
	Branch   string `json:"branch,omitempty"` // empty when detached
	Head     string `json:"head,omitempty"`
	Main     bool   `json:"main"`
	Current  bool   `json:"current"` // contains the caller's directory
	Locked   bool   `json:"locked"`
	Prunable bool   `json:"prunable"` // registered, but the directory is gone
	// Uncommitted, untracked, or hidden by an assume-unchanged/skip-worktree
	// index flag. A status that cannot be read counts as dirty (error says why):
	// unknown state is never treated as clean.
	Dirty bool `json:"dirty"`
	// Whether the branch's work is already in the trunk (ancestry, squash, or
	// rebase). null for a detached checkout, an unreadable status, or when the
	// check failed.
	Merged *bool `json:"merged"`
	// Whether `gwt remove <path>` without flags would remove it. It applies
	// remove's own rule (refusal), so a caller's tag and the removal agree.
	Removable bool   `json:"removable"`
	Error     string `json:"error,omitempty"`
	nests     string // another registered worktree inside this one
}

type Listing struct {
	Trunk     Trunk      `json:"trunk"`
	Worktrees []Worktree `json:"worktrees"`
}

// List reports every registered worktree in Git's order with its dirt, its
// merge verdict against the trunk, and whether remove would take it. It is
// read-only apart from the verdict memo and the dangling objects a squash
// check writes, and never waits on the network unless refresh asks for a
// stale trunk to be fetched first.
func (r *Repo) List(ctx context.Context, refresh bool) (Listing, error) {
	trunk, err := r.Trunk(ctx, refresh)
	if err != nil {
		return Listing{}, err
	}
	list, err := r.registered(ctx)
	if err != nil {
		return Listing{}, err
	}
	memo := r.loadVerdicts()
	parallel(len(list), func(i int) {
		w := &list[i]
		// An unreadable status leaves the verdict unknown too.
		if !w.Prunable && !probe(ctx, w, false) {
			return
		}
		if w.Branch != "" && w.Head != "" {
			v, err := r.merged(ctx, memo, w.Head, trunk.Commit)
			if err != nil {
				w.Error = err.Error()
				return
			}
			w.Merged = &v
		}
		w.Removable = w.refusal(RemoveOptions{}) == nil
	})
	memo.save()
	if list == nil {
		list = []Worktree{}
	}
	return Listing{Trunk: trunk, Worktrees: list}, nil
}

// registered parses Git's registrations in Git's order, skipping a bare main
// repository, and marks main, current and nesting. It probes nothing.
func (r *Repo) registered(ctx context.Context) ([]Worktree, error) {
	out, err := git(ctx, r.dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	current, _ := git(ctx, r.dir, "rev-parse", "--show-toplevel")
	current = canonical(current)
	var list []Worktree
	var real []string
	for i, record := range strings.Split(strings.TrimRight(out, "\x00"), "\x00\x00") {
		var w Worktree
		for field := range strings.SplitSeq(record, "\x00") {
			switch {
			case strings.HasPrefix(field, "worktree "):
				w.Path = strings.TrimPrefix(field, "worktree ")
			case strings.HasPrefix(field, "HEAD "):
				w.Head = strings.TrimPrefix(field, "HEAD ")
			case strings.HasPrefix(field, "branch "):
				w.Branch = strings.TrimPrefix(field, "branch refs/heads/")
			case field == "locked" || strings.HasPrefix(field, "locked "):
				w.Locked = true
			case field == "prunable" || strings.HasPrefix(field, "prunable "):
				w.Prunable = true
			case field == "bare":
				w.Path = "" // a bare main repository has no checkout to list
			}
		}
		if w.Path == "" {
			continue
		}
		w.Main = i == 0
		real = append(real, canonical(w.Path))
		w.Current = current != "" && real[len(real)-1] == current
		list = append(list, w)
	}
	// Removing a checkout takes everything beneath it, another checkout included.
	for i := range list {
		for j, other := range real {
			if j != i && strings.HasPrefix(other, real[i]+string(filepath.Separator)) {
				list[i].nests = list[j].Path
				break
			}
		}
	}
	return list, nil
}

// probe reads a checkout's dirt: what status reports, with every stat field
// Git checks whatever the repository configures (fullStatCheck), and entries
// an assume-unchanged or skip-worktree flag hides from it. With hidden set it
// also finds the edits no stat comparison of Git's sees (hiddenEdit): removal
// needs that before it discards anything, and a listing does not pay for it
// (the lstats took planlab's 23-checkout list from 0.9s to 1.4s), so for such
// an edit removal refuses a checkout list calls removable. A failed probe
// marks the worktree dirty, records the error, and returns false.
func probe(ctx context.Context, w *Worktree, hidden bool) bool {
	status, err := git(ctx, w.Path, append(fullStatCheck, "--no-optional-locks", "status", "--porcelain")...)
	args := []string{"--no-optional-locks", "ls-files", "-v", "-z"}
	if hidden {
		args = append(args, "-s", "--debug")
	}
	var entries []indexEntry
	if err == nil {
		var out []byte
		out, err = gitInput(ctx, w.Path, nil, args...)
		entries = parseIndex(out, hidden)
	}
	w.Dirty = status != ""
	for _, e := range entries {
		if e.tag == 'S' || ('a' <= e.tag && e.tag <= 'z') {
			w.Dirty = true
			break
		}
	}
	if err == nil && hidden && !w.Dirty {
		w.Dirty, err = hiddenEdit(ctx, w.Path, entries)
	}
	if err != nil {
		w.Dirty, w.Error = true, err.Error()
		return false
	}
	return true
}

// indexEntry is what `ls-files -v -s --debug` prints of one entry: its
// flag tag, mode, object, stage, path, and the stat data Git recorded.
type indexEntry struct {
	tag                   byte
	mode, id, stage, path string
	ctimeSec, ctimeNsec   int64
	mtimeSec              int64
	size                  uint32
}

// parseIndex reads `ls-files -v -z`, each entry a NUL-terminated
// "<tag> <path>", or with stat set `ls-files -v -s --debug -z`, each
// "<tag> <mode> <id> <stage>\t<path>" and five lines of stat data after it.
func parseIndex(out []byte, stat bool) []indexEntry {
	chunks := strings.Split(string(out), "\x00")
	var entries []indexEntry
	if !stat {
		for _, c := range chunks {
			if len(c) > 2 {
				entries = append(entries, indexEntry{tag: c[0], path: c[2:]})
			}
		}
		return entries
	}
	for i := 0; i+1 < len(chunks); i++ {
		head := chunks[i]
		if i > 0 {
			// The previous entry's five stat lines precede this header.
			parts := strings.SplitN(head, "\n", 6)
			if len(parts) < 6 {
				break
			}
			head = parts[5]
		}
		meta, path, _ := strings.Cut(head, "\t")
		f := strings.Fields(meta)
		if len(f) != 4 || len(f[0]) != 1 {
			continue
		}
		e := indexEntry{tag: f[0][0], mode: f[1], id: f[2], stage: f[3], path: path}
		lines := strings.SplitN(chunks[i+1], "\n", 6)
		for _, line := range lines[:min(5, len(lines))] {
			for field := range strings.SplitSeq(strings.TrimSpace(line), "\t") {
				key, value, _ := strings.Cut(field, ": ")
				sec, nsec, _ := strings.Cut(value, ":")
				n, _ := strconv.ParseInt(sec, 10, 64)
				switch key {
				case "ctime":
					e.ctimeSec = n
					e.ctimeNsec, _ = strconv.ParseInt(nsec, 10, 64)
				case "mtime":
					e.mtimeSec = n
				case "size":
					e.size = uint32(n)
				}
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// hiddenEdit reports whether a tracked file's content differs from its index
// entry where Git's stat comparison says it cannot. Git records a file's
// ctime to the nanosecond, but Apple's build compares whole seconds, and
// core.trustctime=false or core.checkStat=minimal compare none of it: an edit
// that keeps the size and restores the mtime then looks clean, and removal
// would discard it without a recovery ref. Any write moves the ctime, so each
// file whose ctime moved while its mtime second and size did not is hashed as
// Git hashes it (filters included) and compared with its entry.
func hiddenEdit(ctx context.Context, dir string, entries []indexEntry) (bool, error) {
	suspect := make([]bool, len(entries))
	var differs atomic.Bool
	const chunk = 512 // one hand-off per chunk: a channel send per file cost more than its lstat
	parallel((len(entries)+chunk-1)/chunk, func(c int) {
		for i := c * chunk; i < min((c+1)*chunk, len(entries)); i++ {
			e := entries[i]
			if e.stage != "0" || e.mode != "100644" && e.mode != "100755" && e.mode != "120000" {
				continue
			}
			path := dir + "/" + e.path
			var st unix.Stat_t
			if unix.Lstat(path, &st) != nil {
				continue // status reports a missing file
			}
			if st.Ctim.Sec == e.ctimeSec && st.Ctim.Nsec == e.ctimeNsec || st.Mtim.Sec != e.mtimeSec || uint32(st.Size) != e.size {
				continue // unchanged, or changed where Git looks
			}
			if e.mode != "120000" {
				suspect[i] = true
				continue
			}
			// A symlink's blob is its target, stored as it is; with
			// core.symlinks false Git checks it out as a file holding it.
			var target []byte
			var err error
			if st.Mode&unix.S_IFMT == unix.S_IFLNK {
				var s string
				s, err = os.Readlink(path)
				target = []byte(s)
			} else {
				target, err = os.ReadFile(path)
			}
			if err != nil || objectID(len(e.id)/2, target) != e.id {
				differs.Store(true)
			}
		}
	})
	if differs.Load() {
		return true, nil
	}
	var paths, ids []string
	for i, e := range entries {
		if suspect[i] {
			paths, ids = append(paths, cquote(e.path)), append(ids, e.id)
		}
	}
	if len(paths) == 0 {
		return false, nil
	}
	out, err := gitInput(ctx, dir, []byte(strings.Join(paths, "\n")+"\n"), "hash-object", "--stdin-paths")
	if err != nil {
		return false, err
	}
	return !slices.Equal(strings.Fields(string(out)), ids), nil
}

// fullStatCheck has status compare a file's ctime and its finer stat fields
// whatever the repository configures. With core.trustctime false or
// core.checkStat minimal, an edit that keeps the size and mtime looks clean;
// any write changes a file's ctime, so with these a ctime that moved costs a
// rehash, never a false verdict either way.
var fullStatCheck = []string{"-c", "core.trustctime=true", "-c", "core.checkStat=default"}

// cquote quotes a path the way Git reads a quoted line of --stdin-paths:
// a line that opens with a double quote is unquoted, so every path is
// quoted, which also carries a newline in a name.
func cquote(path string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(path); i++ {
		switch c := path[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// objectID is the Git blob id of data, in the repository's hash.
func objectID(size int, data []byte) string {
	var h hash.Hash = sha1.New()
	if size == sha256.Size {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// canonical compares paths through symlinks (macOS /tmp is /private/tmp).
func canonical(p string) string {
	if p == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}
