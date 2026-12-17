package worktree

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Creation's checkout, and the copy-on-write way of doing it. Where the volume
// clones files (APFS) and the checkout is large, the source checkout's
// directories and files that hold the target commit's tracked contents are
// cloned into the new checkout, so the two share disk blocks until either side
// writes (cow_fill.go). A clone stands in for Git's own write only where gwt
// can prove it holds what Git would have written; everything else is left to
// the checkout `git worktree add` itself runs, which runs last in every case,
// in the same environment, and alone decides success. Where cloning cannot be
// proven equal, which cloneSetup decides before anything is registered,
// creation is plain `git worktree add`.
//
// The source checkout's index is never trusted: Git does not rewrite a file
// when only its attributes change, so a file Git calls clean there can hold
// bytes a fresh checkout would not.
//
// Three differences from plain creation are deliberate. Two describe where the
// bytes came from rather than what they are: a clone keeps its source's
// modification time and macOS's provenance mark (which no process can set or
// remove, and which a plain checkout takes from whichever process ran it). The
// third is post-checkout's environment: `git hook run` exports the new
// worktree's GIT_DIR, which `git worktree add` unsets for that hook, and
// carries core.hooksPath when the caller's resolves elsewhere (finish).

// cloneMinFiles is the smallest checkout, in the main checkout's index
// entries, that creation clones. Below it plain Git is the quicker and the
// disk at stake is small: planlab's 62k-file checkout takes Git 4-6s, about
// 0.08ms a file, so a 10,000-file one takes under the second a clone-made
// worktree may wait out (finish), and writes tens of MB. Every other
// repository on the maintainer's machines is under 1,100 files.
var cloneMinFiles = 10_000

// cloneTrace, when set, receives each step's name and time: what the tests
// read to see which path creation took and what it vouched for.
var cloneTrace io.Writer

// cloneFault, when set, runs once the clones are in place and the worktree
// is registered but not yet checked out; an error it returns is treated as
// populating failing there. A test seam.
var cloneFault func(dest string) error

// errCloneUnsupported means cloning cannot be proven equal here, so creation
// is plain: the volume, the size, or a shape or configuration of the
// repository it does not reproduce.
var errCloneUnsupported = errors.New("cloning unsupported here")

// checkout registers the new worktree and writes its files. args are
// `git worktree add`'s, the commit-ish last.
func (r *Repo) checkout(ctx context.Context, dest string, args []string) error {
	opts := r.parallelCheckout(ctx)
	phase := phases()
	s, err := r.cloneSetup(ctx, dest)
	phase("setup")
	if err != nil {
		if !errors.Is(err, errCloneUnsupported) {
			fmt.Fprintf(r.stderr, "gwt: warning: cannot clone here, checking out instead: %v\n", err)
		}
		_, err := git(ctx, r.dir, append(opts, args...)...)
		return err
	}
	s.opts = opts
	return r.cloneCheckout(ctx, dest, args, s, phase)
}

// prep is what one creation's clone path works from: cloneSetup's findings,
// then the commit and source cloneCheckout reads once the worktree is
// registered, and populate's reading of the source.
type prep struct {
	config gitConfig // the caller's, which the new worktree must read too
	umask  uint32
	hooks  string // where the caller's Git finds hooks, absolute
	opts   []string

	commit, src string // what `git worktree add` checked out, and the source checkout

	srcHead string
	render  rendering
}

// cloneSetup decides, before anything is registered, whether this creation
// can clone, and gathers what it needs to. It reads configuration once, in
// the caller's context; populate checks the new worktree reads the same. The
// commit is left to `git worktree add`, which alone resolves its arguments as
// it checks out (a branch and a tag can share a name).
func (r *Repo) cloneSetup(ctx context.Context, dest string) (prep, error) {
	if !cloneSupported {
		return prep{}, errCloneUnsupported
	}
	// A bare main has no index, so it reads as empty.
	if n := r.indexEntries(); n == 0 || n < cloneMinFiles {
		return prep{}, errCloneUnsupported
	}
	cfg, err := readConfig(ctx, r.dir)
	if err != nil {
		return prep{}, err
	}
	if err := cfg.refusal(); err != nil {
		return prep{}, err
	}
	if os.Getenv("GIT_INDEX_VERSION") != "" {
		return prep{}, errCloneUnsupported // Git would write that index version
	}
	if refs, _ := git(ctx, r.dir, "for-each-ref", "--count=1", "--format=%(refname)", "refs/replace/"); refs != "" {
		return prep{}, errCloneUnsupported // Git would write another blob than the tree names
	}
	// The source is the caller (whose configuration refusal read) or main.
	if sparse, _ := git(ctx, r.main, "config", "--bool", "core.sparseCheckout"); sparse == "true" {
		return prep{}, errCloneUnsupported
	}
	hooks, err := git(ctx, r.dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		return prep{}, err
	}
	// Git writes into an existing empty destination, under its own ACL.
	where := filepath.Dir(dest)
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		where = dest
	}
	umask, err := probeWrite(ctx, where, r.common)
	if err != nil {
		return prep{}, err
	}
	return prep{config: cfg, hooks: hooks, umask: umask}, nil
}

// cloneCheckout registers the worktree locked, as `git worktree add` holds it
// while it checks out, fills it from clones, has Git write the rest, unlocks
// it and runs post-checkout. A failure before the hook removes this worktree
// and its registration, and keeps the branch, as plain creation does; a
// failing hook leaves it, as Git does.
func (r *Repo) cloneCheckout(ctx context.Context, dest string, args []string, s prep, phase func(string)) error {
	add := append(append(s.opts, "worktree", "add", "--no-checkout", "--lock", "--reason", "initializing"), args[2:]...)
	if _, err := git(ctx, r.dir, add...); err != nil {
		return err // Git cleans up its own failure
	}
	phase("worktree add --no-checkout --lock")
	destGit, err := git(ctx, dest, "rev-parse", "--absolute-git-dir")
	if err == nil {
		s.commit, err = git(ctx, dest, "rev-parse", "--verify", "HEAD^{commit}")
	}
	if err == nil {
		s.src = r.source(ctx, s.commit)
		err = r.fill(ctx, dest, destGit, s, phase)
	}
	if err != nil {
		if rerr := r.unregister(ctx, dest, destGit); rerr != nil {
			return fmt.Errorf("%w; and %s could not be removed: %v", err, dest, rerr)
		}
		return err
	}
	return r.finish(ctx, dest, s, phase)
}

// fill populates dest and has Git check it out. Populating can fail and leave
// Git the whole checkout; Git's checkout failing fails creation.
func (r *Repo) fill(ctx context.Context, dest, destGit string, s prep, phase func(string)) error {
	p, err := r.populate(ctx, dest, destGit, s, phase)
	if err == nil && cloneFault != nil {
		err = cloneFault(dest)
	}
	if err != nil {
		if cerr := emptyCheckout(dest, destGit); cerr != nil {
			return errors.Join(err, cerr)
		}
		p = populated{}
		fmt.Fprintf(r.stderr, "gwt: warning: cloning from %s failed, checking out instead: %v\n", s.src, err)
	}
	env := []string{"GIT_DIR=" + destGit, "GIT_WORK_TREE=" + dest}
	if _, err := gitEnv(ctx, dest, env, append(s.opts, "reset", "--hard", "--no-recurse-submodules")...); err != nil {
		return err
	}
	phase("reset --hard")
	// Apple's Git compares ctime in whole seconds and a clone keeps its
	// source's mtime: an edit within the second the newest vouched clone
	// changed in, keeping mtime and size, would go unseen.
	for p.vouched > 0 && time.Now().Unix() <= p.lastCtime {
		time.Sleep(time.Until(time.Unix(p.lastCtime+1, 0)))
	}
	return nil
}

// finish unlocks the complete worktree, as Git does before its hook, even
// when creation is being interrupted, then runs post-checkout with the
// arguments `git worktree add` gives it, from the hooks the caller's Git
// finds (a relative core.hooksPath names the caller's worktree, where the new
// one may lack the hook). Passing that path is visible to the hook, in its
// configuration.
func (r *Repo) finish(ctx context.Context, dest string, s prep, phase func(string)) error {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := git(unlockCtx, r.dir, "worktree", "unlock", dest); err != nil {
		fmt.Fprintf(r.stderr, "gwt: warning: %s stays locked: %v\n", dest, err)
	}
	hook := s.opts
	if here, err := git(ctx, dest, "rev-parse", "--path-format=absolute", "--git-path", "hooks"); err != nil || here != s.hooks {
		hook = append(hook, "-c", "core.hooksPath="+s.hooks)
	}
	zero := strings.Repeat("0", len(s.commit))
	_, err := git(ctx, dest, append(hook, "hook", "run", "--ignore-missing", "post-checkout", "--", zero, s.commit, "1")...)
	phase("post-checkout")
	return err
}

// unregister removes a worktree this creation registered and nothing else,
// on a context of its own, so an interrupted creation is still undone.
func (r *Repo) unregister(ctx context.Context, dest, destGit string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := git(ctx, r.dir, "worktree", "remove", "--force", "--force", dest); err == nil {
		return nil
	}
	err := removeTree(dest)
	// The registration directory is what `git worktree prune` would drop for
	// this worktree alone.
	if destGit != "" && filepath.Dir(destGit) == filepath.Join(r.common, "worktrees") {
		err = errors.Join(err, os.RemoveAll(destGit))
	}
	return err
}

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

// probeWrite creates a directory and a file beside where the worktree will go
// and reads them back: the umask Git's writes get. It also clones a file from the
// repository's volume there, so a volume that cannot clone is known before
// anything is registered, and refuses an access control list a fresh write
// would inherit from above the checkout, which a clone cannot take.
func probeWrite(ctx context.Context, parent, common string) (uint32, error) {
	dir := filepath.Join(parent, fmt.Sprintf(".gwt-probe-%d", os.Getpid()))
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
	if err := clonePath(filepath.Join(common, "index"), filepath.Join(dir, "clone")); err != nil {
		return 0, errCloneUnsupported
	}
	// /bin/ls: -e is BSD's, and a GNU ls may come first on PATH.
	out, err := exec.CommandContext(ctx, "/bin/ls", "-lde", dir, file).Output()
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

// gitConfig is `git config --list -z` read once: each key's last value, and
// whether it was a bare key, which Git reads as true.
type gitConfig struct {
	value map[string]string
	bare  map[string]bool
}

func readConfig(ctx context.Context, dir string) (gitConfig, error) {
	out, err := git(ctx, dir, "config", "--list", "-z")
	if err != nil {
		return gitConfig{}, err
	}
	c := gitConfig{value: map[string]string{}, bare: map[string]bool{}}
	for rec := range strings.SplitSeq(out, "\x00") {
		if rec == "" {
			continue
		}
		key, value, hasValue := strings.Cut(rec, "\n")
		c.value[key], c.bare[key] = value, !hasValue
	}
	return c, nil
}

// same reports whether two contexts read the same value for every key but a
// branch's: registering a tracked branch writes its branch.<name>.* keys, and
// none of those reaches a checkout.
func (c gitConfig) same(o gitConfig) bool {
	for _, pair := range [][2]gitConfig{{c, o}, {o, c}} {
		a, b := pair[0], pair[1]
		for k, v := range a.value {
			if w, ok := b.value[k]; !strings.HasPrefix(k, "branch.") && (!ok || w != v || a.bare[k] != b.bare[k]) {
				return false
			}
		}
	}
	return true
}

func (c gitConfig) get(key string) (string, bool) {
	v, ok := c.value[key]
	return v, ok
}

// boolean is Git's reading of a boolean key, ok false for a value it rejects.
func (c gitConfig) boolean(key string, def bool) (value, ok bool) {
	v, set := c.value[key]
	switch {
	case !set:
		return def, true
	case c.bare[key]:
		return true, true
	}
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true, true
	case "false", "no", "off", "":
		return false, true
	}
	if n, err := strconv.ParseInt(v, 0, 64); err == nil {
		return n != 0, true
	}
	return false, false
}

// on is boolean with an unreadable value counted as set: the fail-closed
// reading for a key that, set, refuses cloning.
func (c gitConfig) on(key string, def bool) bool {
	v, ok := c.boolean(key, def)
	return v || !ok
}

// refusal names the configuration cloning does not reproduce:
//   - core.autocrlf true or core.eol crlf, which turn text into CRLF by
//     configuration rather than by an attribute check-attr shows;
//   - core.trustctime false or core.checkStat minimal, under which Git sees an
//     edit only through the mtime, and a clone keeps an old one;
//   - an index format or flags Git would write and gwt's index does not
//     (index.version, feature.manyFiles, core.ignoreStat);
//   - a smudge or process filter other than Git LFS's own, as `git lfs
//     install` writes it (lfsCommands), since Git runs it with the clones
//     already beside it, which plain creation has not yet written, and a
//     driver named set, unset or unspecified, which check-attr prints the
//     same as those states.
func (c gitConfig) refusal() error {
	if v, set := c.get("core.autocrlf"); set && !strings.EqualFold(v, "input") && c.on("core.autocrlf", false) {
		return errCloneUnsupported
	}
	if v, _ := c.get("core.eol"); strings.EqualFold(v, "crlf") {
		return errCloneUnsupported
	}
	if trust, ok := c.boolean("core.trustctime", true); !trust || !ok {
		return errCloneUnsupported
	}
	if v, _ := c.get("core.checkstat"); strings.EqualFold(v, "minimal") {
		return errCloneUnsupported
	}
	if _, set := c.get("index.version"); set || c.on("feature.manyfiles", false) || c.on("core.ignorestat", false) {
		return errCloneUnsupported
	}
	if c.on("core.sparsecheckout", false) {
		return errCloneUnsupported
	}
	for key, value := range c.value {
		name, kind, ok := filterDriver(key)
		if !ok {
			continue
		}
		if name == "set" || name == "unset" || name == "unspecified" {
			return errCloneUnsupported
		}
		if (kind == "smudge" || kind == "process") && !(name == "lfs" && lfsCommands[value]) {
			return errCloneUnsupported
		}
	}
	return nil
}

// lfsCommands are the filter commands `git lfs install` writes, with and
// without --skip-smudge: Git LFS's smudge reads no sibling file.
var lfsCommands = map[string]bool{
	"git-lfs smudge -- %f":          true,
	"git-lfs smudge --skip -- %f":   true,
	"git-lfs filter-process":        true,
	"git-lfs filter-process --skip": true,
}

// filterDriver splits filter.<name>.<kind>.
func filterDriver(key string) (name, kind string, ok bool) {
	rest, ok := strings.CutPrefix(key, "filter.")
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, ".")
	if i < 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// rendering is what decides conversions beyond the attributes: whether Git
// LFS's own smudge writes the objects, and if not why, where they live, and
// which paths the target's fetch exclusion may leave as pointers.
type rendering struct {
	lfs     bool
	why     string   // what keeps the store out; set exactly when lfs is not
	objects string   // the local LFS object store
	exclude []string // the target .lfsconfig's excluded paths, lowercased
}

// rendering: the LFS smudge counts only as `git lfs install` writes it,
// unskipped, with no fetch filter in the configuration, no relocated store
// and no .lfsconfig in the target that lfsExclusions refuses, and with
// git-lfs at hand to run it. lfsconfig is the target's .lfsconfig, nil when
// it has none. Each refusal is its reason: the store is used exactly when
// none applies, so none can turn it off without saying why.
func (c gitConfig) rendering(objects string, lfsconfig map[string][]string) rendering {
	process, _ := c.get("filter.lfs.process")
	smudge, _ := c.get("filter.lfs.smudge")
	include, _ := c.get("lfs.fetchinclude")
	exclude, _ := c.get("lfs.fetchexclude")
	storage, _ := c.get("lfs.storage")
	skip := os.Getenv("GIT_LFS_SKIP_SMUDGE")
	_, lookErr := exec.LookPath("git-lfs")
	paths, why := lfsExclusions(lfsconfig)
	for _, r := range []struct {
		applies bool
		why     string
	}{
		{!(process == "git-lfs filter-process" || process == "" && smudge == "git-lfs smudge -- %f"), "Git's lfs filter is not the one `git lfs install` writes"},
		{!(skip == "" || skip == "0" || strings.EqualFold(skip, "false")), "GIT_LFS_SKIP_SMUDGE is set"},
		{include != "", "Git's configuration sets lfs.fetchinclude"},
		{exclude != "", "Git's configuration sets lfs.fetchexclude"},
		{storage != "", "Git's configuration sets lfs.storage"},
		{lookErr != nil, "git-lfs is not on PATH"},
	} {
		if r.applies {
			why = r.why
			break
		}
	}
	return rendering{lfs: why == "", why: why, objects: objects, exclude: paths}
}

// lfsExclusions reads a target .lfsconfig. Git LFS's smudge writes the
// pointer, not the object, for a path its fetch exclusion matches, even when
// the store holds the object (git-lfs 3.8.1, measured on planlab's
// playgrounds/font-studio). A .lfsconfig is accepted when it sets only the
// remote's location, which a smudge from the store never reads, and
// exclusions of literal paths, which excluded bounds without Git LFS's
// matcher. A fetch inclusion, a pattern, or any other key refuses the store
// for every path, as before .lfsconfig was read, and the refusal is its
// reason; "" accepts.
func lfsExclusions(lfsconfig map[string][]string) ([]string, string) {
	var paths []string
	for _, key := range slices.Sorted(maps.Keys(lfsconfig)) {
		switch {
		case key == "lfs.fetchexclude":
			for _, v := range lfsconfig[key] {
				for p := range strings.SplitSeq(v, ",") {
					p = strings.Trim(strings.TrimSpace(p), "/")
					if !literalPath(p) {
						return nil, fmt.Sprintf("the target's .lfsconfig excludes %q, which is not a literal path", p)
					}
					paths = append(paths, strings.ToLower(p))
				}
			}
		case key == "lfs.url", key == "lfs.pushurl",
			strings.HasPrefix(key, "remote.") && (strings.HasSuffix(key, ".lfsurl") || strings.HasSuffix(key, ".lfspushurl")):
		default:
			return nil, "the target's .lfsconfig sets " + key
		}
	}
	return paths, ""
}

// literalPath is a relative path in plain ASCII with no glob syntax, no dot
// segment and no escape: one that any matcher can match only where its text
// occurs in the path.
func literalPath(p string) bool {
	if p == "" || strings.ContainsAny(p, `*?[]{}!\`) {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	for i := range len(p) {
		if p[i] < 0x20 || p[i] >= 0x7f {
			return false
		}
	}
	return true
}

// excluded reports whether a fetch exclusion could match path: whether one of
// the excluded paths occurs in it, in any case. That bounds every way Git LFS
// matches a literal (anchored, at any depth, as a prefix), so a path it clears
// is one the smudge writes from the store.
func (r rendering) excluded(path string) bool {
	lower := strings.ToLower(path)
	for _, p := range r.exclude {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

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
