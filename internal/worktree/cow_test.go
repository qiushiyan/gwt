//go:build darwin

package worktree

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The clone path's one promise: a worktree equals what plain creation makes
// of the same commit, in bytes, modes, flags and extended attributes, and
// creation succeeds or fails where plain creation does. Each test builds a
// main checkout in the shape that once broke it and compares the clone-made
// worktree with a plain one.

// The clone path is macOS's (this file builds only there); a volume that
// cannot clone, such as a temporary directory elsewhere, skips.
func needClones(t *testing.T) {
	t.Helper()
	if !cloneSupported {
		t.Skip("the volume clone path is macOS-only")
	}
	// The fixtures are far below the size creation clones from.
	saved := cloneMinFiles
	cloneMinFiles = 0
	t.Cleanup(func() { cloneMinFiles = saved })
}

// plainAndCloned creates the branch twice from base, once plainly and once
// through the clone path, and returns both paths.
func (f *fixture) plainAndCloned(branch, base string) (plain, cloned string) {
	f.t.Helper()
	f.cloning(false)
	plain = f.create(CreateOptions{Branch: branch + "-plain", Base: base}).Path
	f.cloning(true)
	cloned = f.create(CreateOptions{Branch: branch, Base: base}).Path
	return plain, cloned
}

// cloning has creation take the clone path at any size, or never.
func (f *fixture) cloning(on bool) {
	cloneMinFiles = math.MaxInt
	if on {
		cloneMinFiles = 0
	}
}

// shape is every path below dir but .git: type, permissions, BSD flags,
// content or link target, and extended attributes with their values, but for
// provenance's, which records the writing process.
func shape(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if rel == ".git" || rel == "." {
			return nil
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		names, _ := xattrs(path)
		var attrs []string
		for _, n := range names {
			if n == provenance {
				attrs = append(attrs, n) // its value is the writing process's
				continue
			}
			buf := make([]byte, 1024)
			k, _ := unix.Lgetxattr(path, n, buf)
			attrs = append(attrs, n+"="+hex.EncodeToString(buf[:max(k, 0)]))
		}
		desc := fmt.Sprintf("%v flags=%x %v", info.Mode(), fileFlags(&st), attrs)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			desc += " -> " + target
		case info.Mode().IsRegular():
			data, _ := os.ReadFile(path)
			desc += fmt.Sprintf(" %q", data)
		}
		out[rel] = desc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameShape(t *testing.T, plain, cloned string) {
	t.Helper()
	want, got := shape(t, plain), shape(t, cloned)
	for path, w := range want {
		if got[path] != w {
			t.Errorf("%s: cloned %s, plain %s", path, got[path], w)
		}
	}
	for path, g := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("%s: only in the cloned worktree: %s", path, g)
		}
	}
}

func (f *fixture) commitAll(msg string) {
	f.t.Helper()
	f.mustGit(f.dir, "add", "-A")
	f.mustGit(f.dir, "commit", "-qm", msg)
}

// fileTree commits enough files under nested directories that whole
// directories clone, plus an executable and a symlink: 42 regular files.
func (f *fixture) fileTree() {
	f.t.Helper()
	for i := range 40 {
		write(f.t, filepath.Join(f.dir, "deep", fmt.Sprintf("d%d", i%4), fmt.Sprintf("f%d.txt", i)), fmt.Sprintf("line %d\nmore\n", i), 0o644)
	}
	write(f.t, filepath.Join(f.dir, "bin", "run"), "#!/bin/sh\necho run\n", 0o755)
	if err := os.Symlink("run", filepath.Join(f.dir, "bin", "alias")); err != nil {
		f.t.Fatal(err)
	}
	write(f.t, filepath.Join(f.dir, "top.txt"), "top\n", 0o644)
	f.commitAll("tree")
}

// rerender has Git write deep/ again under the attributes in force, as a
// checkout that changes those blobs would.
func (f *fixture) rerender() {
	f.t.Helper()
	os.RemoveAll(filepath.Join(f.dir, "deep"))
	f.mustGit(f.dir, "checkout", "-q", "--", "deep")
}

func (f *fixture) traced() {
	f.t.Helper()
	cloneTrace = &f.log
	f.t.Cleanup(func() { cloneTrace = nil })
}

func TestClonedWorktreeEqualsPlain(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	f.traced()
	plain, cloned := f.plainAndCloned("same", "main")
	sameShape(t, plain, cloned)
	if !strings.Contains(f.log.String(), "verify 42 of 42") {
		t.Fatalf("expected every regular file vouched for:\n%s", f.log.String())
	}
	if out := f.mustGit(cloned, "status", "--porcelain"); out != "" {
		t.Fatalf("status: %q", out)
	}
}

// A directory cloned whole where the trees differ: files the target lacks,
// changed files, and a file that became a directory and the reverse.
func TestClonedWorktreeAtAnotherCommit(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	target := f.mustGit(f.dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.dir, "deep", "d0", "f0.txt"), "changed on main\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d1", "new-on-main.txt"), "only on main\n", 0o644)
	os.Remove(filepath.Join(f.dir, "deep", "d2", "f2.txt"))
	write(t, filepath.Join(f.dir, "deep", "d2", "f2.txt", "inside"), "a dir now\n", 0o644)
	os.RemoveAll(filepath.Join(f.dir, "deep", "d3"))
	write(t, filepath.Join(f.dir, "deep", "d3"), "a file now\n", 0o644)
	f.commitAll("main moves on")
	plain, cloned := f.plainAndCloned("older", target)
	sameShape(t, plain, cloned)
}

// Nothing of the main checkout's own reaches the clone: an unstaged edit, a
// staged one, an untracked file and an ignored directory.
func TestClonedWorktreeLeavesMainsDirtBehind(t *testing.T) {
	needClones(t)
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitignore"), "ignored/\n", 0o644)
	f.fileTree()
	write(t, filepath.Join(f.dir, "deep", "d0", "f0.txt"), "unstaged\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d1", "f1.txt"), "staged\n", 0o644)
	f.mustGit(f.dir, "add", "deep/d1/f1.txt")
	write(t, filepath.Join(f.dir, "deep", "d2", "untracked.txt"), "mine\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d3", "ignored", "x"), "mine\n", 0o644)
	plain, cloned := f.plainAndCloned("dirty", "main")
	sameShape(t, plain, cloned)
}

// Git writes a file afresh only when its blob changes, so the main checkout can
// hold bytes rendered under attributes the target no longer has. The target's
// attributes decide, read as Git's convert_attrs reads them.
func TestClonedWorktreeFollowsTheTargetsAttributes(t *testing.T) {
	needClones(t)
	for name, c := range map[string]struct {
		mainAttrs, targetAttrs, info string
		dirtyAttrs                   bool
	}{
		"the target asks for CRLF":               {targetAttrs: "deep/** text eol=crlf\n"},
		"the target drops CRLF":                  {mainAttrs: "deep/** text eol=crlf\n", targetAttrs: "deep/** text eol=lf\n"},
		"info/attributes asks for CRLF":          {info: "deep/** text eol=crlf\n"},
		"the target adds an ident":               {targetAttrs: "deep/** ident\n"},
		"main's attributes are unstaged":         {dirtyAttrs: true},
		"text eol=crlf beats -crlf":              {targetAttrs: "deep/** text eol=crlf -crlf\n"},
		"crlf=input yields to eol=crlf":          {targetAttrs: "deep/** crlf=input eol=crlf\n"},
		"eol=crlf alone makes text":              {targetAttrs: "deep/** eol=crlf\n"},
		"-text keeps LF despite eol=crlf":        {targetAttrs: "deep/** -text eol=crlf\n"},
		"a string text value is not unset":       {targetAttrs: "deep/** text=unset eol=crlf\n"},
		"working-tree-encoding converts":         {targetAttrs: "deep/** working-tree-encoding=UTF-16\n"},
		"an unconfigured filter writes verbatim": {targetAttrs: "deep/** filter=nosuchdriver\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if c.mainAttrs != "" {
				write(t, filepath.Join(f.dir, ".gitattributes"), c.mainAttrs, 0o644)
			}
			f.fileTree()
			if c.mainAttrs != "" {
				f.rerender()
			}
			if c.targetAttrs != "" {
				// Only the attributes change; the blobs stay as they are.
				write(t, filepath.Join(f.dir, ".gitattributes"), c.targetAttrs, 0o644)
				f.mustGit(f.dir, "add", ".gitattributes")
				f.mustGit(f.dir, "commit", "-qm", "attributes")
			}
			if c.dirtyAttrs {
				write(t, filepath.Join(f.dir, ".gitattributes"), "deep/** text eol=crlf\n", 0o644)
				f.rerender()
			}
			if c.info != "" {
				write(t, filepath.Join(f.r.common, "info", "attributes"), c.info, 0o644)
			}
			plain, cloned := f.plainAndCloned("attrs", "main")
			sameShape(t, plain, cloned)
		})
	}
}

// Configuration that turns text into CRLF, ignores ctime, or names a filter
// driver as check-attr prints a state is not reproduced: those creations
// check out plainly, and so equal plain creation trivially.
func TestClonedWorktreeRefusesConfigItCannotReproduce(t *testing.T) {
	needClones(t)
	for name, kv := range map[string][2]string{
		"autocrlf TRUE":                {"core.autocrlf", "TRUE"},
		"autocrlf 1":                   {"core.autocrlf", "1"},
		"autocrlf yes":                 {"core.autocrlf", "yes"},
		"eol CRLF":                     {"core.eol", "CRLF"},
		"trustctime off":               {"core.trustctime", "off"},
		"checkStat minimal":            {"core.checkStat", "minimal"},
		"a driver named unspecified":   {"filter.unspecified.smudge", "false"},
		"a driver named unset":         {"filter.unset.smudge", "cat"},
		"autocrlf input still clones?": {"core.autocrlf", "input"},
		"a bare autocrlf key":          {"core.autocrlf", ""},
		"a replace ref":                {"replace", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			write(t, filepath.Join(f.dir, ".gitattributes"), "deep/** text\n", 0o644)
			f.fileTree()
			switch {
			case kv[0] == "replace":
				old := f.mustGit(f.dir, "rev-parse", "HEAD:top.txt")
				write(t, filepath.Join(f.home, "replacement"), "TOP\n", 0o644)
				f.mustGit(f.dir, "replace", old, f.mustGit(f.dir, "hash-object", "-w", filepath.Join(f.home, "replacement")))
			case kv[1] == "":
				data, _ := os.ReadFile(filepath.Join(f.r.common, "config"))
				write(t, filepath.Join(f.r.common, "config"), string(data)+"[core]\n\tautocrlf\n", 0o644)
			default:
				f.mustGit(f.dir, "config", kv[0], kv[1])
			}
			f.traced()
			plain, cloned := f.plainAndCloned("config", "main")
			sameShape(t, plain, cloned)
			cloning := strings.Contains(f.log.String(), "gwt: cow: clone")
			if want := kv[1] == "input"; cloning != want {
				t.Fatalf("cloning %v, want %v:\n%s", cloning, want, f.log.String())
			}
		})
	}
}

// A filter that fails makes plain creation fail and leave nothing; so does
// the clone path, even where every file could have been cloned. The branch
// stays, as Git leaves it. A filter that would succeed on a second try still
// fails: Git's one checkout decides.
func TestClonedWorktreeFailsWhereGitFails(t *testing.T) {
	needClones(t)
	for name, smudge := range map[string]string{
		"always":    "false",
		"only once": `sh -c 'if [ -e "$0" ]; then cat; else touch "$0"; exit 1; fi' "$GWT_TEST_MARK"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.fileTree()
			t.Setenv("GWT_TEST_MARK", filepath.Join(f.home, "smudged-once"))
			write(t, filepath.Join(f.r.common, "info", "attributes"), "top.txt filter=broken\n", 0o644)
			f.mustGit(f.dir, "config", "filter.broken.smudge", smudge)
			f.mustGit(f.dir, "config", "filter.broken.clean", "cat")
			f.mustGit(f.dir, "config", "filter.broken.required", "true")
			_, err := f.r.Create(context.Background(), CreateOptions{Branch: "broken", Base: "main", NonInteractive: true})
			if err == nil {
				t.Fatal("creation succeeded past a failing required filter")
			}
			dest := filepath.Join(f.r.root, "broken")
			if f.exists(dest) {
				t.Fatalf("left %s behind", dest)
			}
			if strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), dest) {
				t.Fatal("left the registration behind")
			}
			if !f.hasRef("refs/heads/broken") {
				t.Fatal("removed the branch, which Git keeps")
			}
		})
	}
}

// A clone carries its source's permissions, BSD flags and extended
// attributes; Git's write carries the umask's, none, and only macOS's
// provenance mark. An immutable file must not stop Git overwriting or gwt
// removing what it does not keep.
func TestClonedWorktreeHasGitsMetadata(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	target := f.mustGit(f.dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.dir, "deep", "d3", "only-main", "x.txt"), "x\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d3", "f3.txt"), "changed on main\n", 0o644)
	f.commitAll("main only")
	deep := filepath.Join(f.dir, "deep")
	var flagged []string
	for _, c := range []struct {
		path string
		do   func(string) error
	}{
		{filepath.Join(deep, "d0", "f0.txt"), func(p string) error { return os.Chmod(p, 0o600) }},
		{filepath.Join(deep, "d1"), func(p string) error { return os.Chmod(p, 0o700) }},
		{filepath.Join(deep, "d2", "f2.txt"), func(p string) error { return unix.Setxattr(p, "user.gwt-test", []byte("mine"), 0) }},
		{filepath.Join(deep, "d3"), func(p string) error { return unix.Setxattr(p, "user.gwt-test", []byte("mine"), 0) }},
		{filepath.Join(deep, "d0", "f4.txt"), func(p string) error { return unix.Chflags(p, unix.UF_HIDDEN) }},
		{filepath.Join(deep, "d1", "f1.txt"), func(p string) error { return unix.Chflags(p, unix.UF_NODUMP) }},
		{filepath.Join(deep, "d2"), func(p string) error { return unix.Chflags(p, unix.UF_HIDDEN) }},
		{filepath.Join(deep, "d2", "f6.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(deep, "d3", "f3.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(deep, "d3", "only-main", "x.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
	} {
		if err := c.do(c.path); err != nil {
			t.Fatal(err)
		}
		flagged = append(flagged, c.path)
	}
	t.Cleanup(func() {
		for _, p := range flagged {
			unix.Chflags(p, 0)
		}
	})
	f.mustGit(f.dir, "update-index", "-q", "--refresh")
	plain, cloned := f.plainAndCloned("meta", "main")
	sameShape(t, plain, cloned)
	plain, cloned = f.plainAndCloned("meta-older", target)
	sameShape(t, plain, cloned)
}

// A read-only directory of main's that the target lacks is still removed.
func TestClonedWorktreeRemovesReadOnlyStrays(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	target := f.mustGit(f.dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.dir, "deep", "d0", "only-main", "x.txt"), "x\n", 0o644)
	f.commitAll("main only")
	only := filepath.Join(f.dir, "deep", "d0", "only-main")
	if err := os.Chmod(only, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(only, 0o755) })
	plain, cloned := f.plainAndCloned("readonly", target)
	sameShape(t, plain, cloned)
	if strings.Contains(f.log.String(), "warning") {
		t.Fatalf("warned:\n%s", f.log.String())
	}
}

// What Git runs around plain creation's checkout runs around the clone
// path's, in the same environment: the index and reference hooks, the
// reflog and ORIG_HEAD of the reset `git worktree add` runs, post-checkout
// with its arguments, and a filter's view of Git's variables.
func TestClonedWorktreeRunsGitsHooks(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	logFile := filepath.Join(f.home, "hooks.log")
	record := `echo "$0 $* $(env | grep -o '^GIT_[A-Z_]*' | sort | tr '\n' ' ')" >> "` + logFile + `"`
	for _, hook := range []string{"post-index-change", "post-checkout", "reference-transaction"} {
		write(t, filepath.Join(f.r.common, "hooks", hook), "#!/bin/sh\ncat >/dev/null\n"+record+"\n", 0o755)
	}
	write(t, filepath.Join(f.r.common, "info", "attributes"), "top.txt filter=probe\n", 0o644)
	f.mustGit(f.dir, "config", "filter.probe.smudge", `sh -c 'echo "filter $(env | grep -o "^GIT_[A-Z_]*" | sort | tr "\n" " ")" >> "$0"; cat' "`+logFile+`"`)
	f.mustGit(f.dir, "config", "filter.probe.clean", "cat")
	run := func(branch string, cow bool) string {
		f.cloning(cow)
		os.Remove(logFile)
		x := f.create(CreateOptions{Branch: branch, Base: "main"})
		data, _ := os.ReadFile(logFile)
		out := strings.ReplaceAll(string(data), f.mustGit(f.dir, "rev-parse", "HEAD"), "HEAD")
		out = strings.ReplaceAll(out, filepath.Join(f.r.common, "hooks")+"/", "")
		out += "reflog: " + f.mustGit(x.Path, "reflog", "-1", "--format=%gs", "HEAD") + "\n"
		out += "ORIG_HEAD: " + strings.ReplaceAll(f.mustGit(x.Path, "rev-parse", "--verify", "ORIG_HEAD"), f.mustGit(f.dir, "rev-parse", "HEAD"), "HEAD") + "\n"
		return out
	}
	plain := run("hooks-plain", false)
	// The one difference finishCheckout names: `git hook run` exports GIT_DIR,
	// the new worktree's, where `git worktree add` unsets it for post-checkout.
	var lines []string
	for line := range strings.Lines(run("hooks", true)) {
		if strings.HasPrefix(line, "post-checkout ") {
			line = strings.Replace(line, " GIT_DIR ", " ", 1)
		}
		lines = append(lines, line)
	}
	cloned := strings.Join(lines, "")
	if !strings.Contains(plain, "post-checkout 0000000000000000000000000000000000000000 HEAD 1 GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_CONFIG_PARAMETERS GIT_EDITOR") {
		t.Fatalf("plain post-checkout environment changed; revisit the named difference:\n%s", plain)
	}
	if cloned != plain || !strings.Contains(plain, "post-index-change 1 0") || !strings.Contains(plain, "filter ") {
		t.Fatalf("around the clone path's checkout:\n%s\naround plain creation's:\n%s", cloned, plain)
	}
}

// Apple's Git compares ctime in whole seconds and a clone keeps its source's
// mtime, so creation returns only once that second has passed: an edit right
// after, which keeps the size and restores the mtime, still shows.
func TestEditRightAfterCloningShows(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	// Old mtimes in main, so the clones are not racily clean and only ctime
	// can reveal the edit.
	f.age()
	x := f.create(CreateOptions{Branch: "edit", Base: "main"})
	p := filepath.Join(x.Path, "top.txt")
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("TOP\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if out := f.mustGit(x.Path, "status", "--porcelain"); out != " M top.txt" {
		t.Fatalf("status after an edit: %q", out)
	}
}

// A linked worktree already at the commit is the closer source: stacking a
// branch on it clones what it holds rather than main's other tree.
func TestStackedCreationClonesFromTheCaller(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	caller := f.create(CreateOptions{Branch: "caller", Base: "main"})
	write(t, filepath.Join(caller.Path, "deep", "d0", "f0.txt"), "caller's work\n", 0o644)
	f.mustGit(caller.Path, "commit", "-qam", "caller work")
	r, err := Open(context.Background(), caller.Path, f.home, &f.log)
	if err != nil {
		t.Fatal(err)
	}
	same := func(a, b string) bool {
		ra, _ := filepath.EvalSymlinks(a)
		rb, _ := filepath.EvalSymlinks(b)
		return ra == rb
	}
	if got := r.source(context.Background(), f.mustGit(caller.Path, "rev-parse", "HEAD")); !same(got, caller.Path) {
		t.Fatalf("source %s, want the caller %s", got, caller.Path)
	}
	if got := r.source(context.Background(), f.mustGit(f.dir, "rev-parse", "HEAD")); !same(got, f.dir) {
		t.Fatalf("source %s for main's commit, want main", got)
	}
}

func TestDecideConversion(t *testing.T) {
	base := func(kv ...string) map[string]string {
		a := map[string]string{}
		for _, k := range []string{"filter", "text", "eol", "crlf", "ident", "working-tree-encoding"} {
			a[k] = "unspecified"
		}
		for i := 0; i+1 < len(kv); i += 2 {
			a[kv[i]] = kv[i+1]
		}
		return a
	}
	lfsOn, plain := rendering{lfs: true}, rendering{}
	for _, c := range []struct {
		r     rendering
		attrs map[string]string
		want  conversion
	}{
		{plain, base(), verbatim},
		{plain, base("text", "set"), verbatim},
		{plain, base("text", "auto", "eol", "lf"), verbatim},
		{plain, base("text", "set", "eol", "crlf"), other},
		{plain, base("eol", "crlf"), other},
		{plain, base("text", "unset", "eol", "crlf"), other}, // -text, or the string "unset"
		{plain, base("text", "set", "crlf", "unset", "eol", "crlf"), other},
		{plain, base("crlf", "input", "eol", "crlf"), other},
		{plain, base("crlf", "unset", "eol", "crlf"), other},
		{plain, base("crlf", "input"), verbatim},
		{plain, base("ident", "set"), other},
		{plain, base("working-tree-encoding", "UTF-16"), other},
		{plain, base("filter", "lfs"), other},
		{lfsOn, base("filter", "lfs", "text", "unset"), lfsSmudge},
		{lfsOn, base("filter", "lfs", "text", "set", "eol", "crlf"), other},
		{lfsOn, base("filter", "custom"), other},
		{plain, base("filter", "unset"), verbatim},
	} {
		if got := c.r.decide(c.attrs); got != c.want {
			t.Errorf("%+v %v: %v, want %v", c.r, c.attrs, got, c.want)
		}
	}
}

// lfsFake is a stand-in git-lfs on PATH, configured as `git lfs install`
// writes the smudge and clean commands: smudge reads the object the pointer
// names from the local store, clean stores content and prints its pointer
// (passing a pointer through, as git-lfs does).
func lfsFake(t *testing.T, f *fixture) {
	t.Helper()
	bin := filepath.Join(f.home, "bin")
	write(t, filepath.Join(bin, "git-lfs"), `#!/bin/sh
store="$(git rev-parse --path-format=absolute --git-common-dir)/lfs/objects"
case "$1" in
smudge)
	ptr=$(cat)
	oid=$(printf '%s\n' "$ptr" | sed -n 's/^oid sha256://p')
	[ -n "$oid" ] || { printf '%s' "$ptr"; exit 0; }
	obj="$store/$(echo "$oid" | cut -c1-2)/$(echo "$oid" | cut -c3-4)/$oid"
	[ -f "$obj" ] || { echo "object $oid missing" >&2; exit 2; }
	cat "$obj" ;;
clean)
	t=$(mktemp); cat > "$t"
	if head -1 "$t" | grep -q '^version https://git-lfs'; then cat "$t"; exit 0; fi
	oid=$(shasum -a 256 "$t" | cut -d' ' -f1)
	size=$(wc -c < "$t" | tr -d ' ')
	d="$store/$(echo "$oid" | cut -c1-2)/$(echo "$oid" | cut -c3-4)"
	mkdir -p "$d"; cp "$t" "$d/$oid"
	printf 'version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %s\n' "$oid" "$size" ;;
esac
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	f.mustGit(f.dir, "config", "filter.lfs.smudge", "git-lfs smudge -- %f")
	f.mustGit(f.dir, "config", "filter.lfs.clean", "git-lfs clean -- %f")
	f.mustGit(f.dir, "config", "filter.lfs.required", "true")
	write(t, filepath.Join(f.dir, ".gitattributes"), "assets/** filter=lfs -text\n", 0o644)
	for i := range 5 {
		write(t, filepath.Join(f.dir, "assets", fmt.Sprintf("a%d.bin", i)), strings.Repeat(fmt.Sprint(i), 4000), 0o644)
	}
	f.fileTree() // 42 + .gitattributes + 5 assets = 48 regular files
}

func lfsObject(t *testing.T, f *fixture, path string) string {
	t.Helper()
	ptr := f.mustGit(f.dir, "cat-file", "-p", "HEAD:"+path)
	oid, _ := parsePointer([]byte(ptr + "\n"))
	return filepath.Join(f.r.common, "lfs", "objects", oid[0:2], oid[2:4], oid)
}

// A file Git LFS would smudge is the object its pointer names, cloned from
// the local store, whatever main holds there: here a pointer left unsmudged.
func TestClonedLFSFilesHoldTheirObjects(t *testing.T) {
	needClones(t)
	f := setup(t)
	lfsFake(t, f)
	// One pointer left unsmudged in main, written by Git with the smudge
	// skipped, as GIT_LFS_SKIP_SMUDGE leaves it: clean in main's own eyes.
	os.Remove(filepath.Join(f.dir, "assets", "a0.bin"))
	f.mustGit(f.dir, "-c", "filter.lfs.smudge=cat", "checkout", "-q", "--", "assets/a0.bin")
	if out := f.mustGit(f.dir, "status", "--porcelain"); out != "" {
		t.Fatalf("main should be clean: %q", out)
	}
	f.traced()
	plain, cloned := f.plainAndCloned("lfs", "main")
	sameShape(t, plain, cloned)
	if !strings.Contains(f.log.String(), "verify 43 of 43") || !strings.Contains(f.log.String(), "lfs 5 of 5") {
		t.Fatalf("expected every file vouched for, the LFS ones from the store:\n%s", f.log.String())
	}
}

// An object missing from the local store makes Git LFS's smudge fail, so plain
// creation fails; the clone path must not succeed on main's copy. Main's
// entries are old, as a checkout in use has them: a racily clean entry would
// have Git run the clean filter while gwt reads main's dirt, and Git LFS's
// clean stores the object again, as any `git status` in main would.
func TestClonedLFSNeedsTheObjectLocally(t *testing.T) {
	needClones(t)
	f := setup(t)
	lfsFake(t, f)
	f.age()
	object := lfsObject(t, f, "assets/a1.bin")
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	for _, cow := range []bool{false, true} {
		f.cloning(cow)
		branch := fmt.Sprintf("missing-%v", cow)
		if _, err := f.r.Create(context.Background(), CreateOptions{Branch: branch, Base: "main", NonInteractive: true}); err == nil {
			t.Fatalf("cloning %v: creation succeeded without the object", cow)
		}
		if f.exists(filepath.Join(f.r.root, branch)) {
			t.Fatalf("cloning %v: left the worktree behind", cow)
		}
	}
	if f.exists(object) {
		t.Fatal("the object came back; the test no longer covers a missing one")
	}
}

// An object the smudge cannot read fails plain creation, and the clone path;
// one whose bytes are wrong is what both write, since the smudge copies the
// store's file as it is.
func TestClonedLFSFollowsTheStore(t *testing.T) {
	needClones(t)
	t.Run("unreadable", func(t *testing.T) {
		f := setup(t)
		lfsFake(t, f)
		f.age()
		object := lfsObject(t, f, "assets/a2.bin")
		if err := os.Chmod(object, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(object, 0o644) })
		for _, cow := range []bool{false, true} {
			f.cloning(cow)
			if _, err := f.r.Create(context.Background(), CreateOptions{Branch: fmt.Sprintf("unreadable-%v", cow), Base: "main", NonInteractive: true}); err == nil {
				t.Fatalf("cloning %v: creation succeeded with an unreadable object", cow)
			}
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		f := setup(t)
		lfsFake(t, f)
		f.age()
		object := lfsObject(t, f, "assets/a3.bin")
		if err := os.WriteFile(object, []byte(strings.Repeat("X", 4000)), 0o644); err != nil {
			t.Fatal(err)
		}
		plain, cloned := f.plainAndCloned("corrupt", "main")
		sameShape(t, plain, cloned)
	})
}

// age gives main's files an hour-old mtime and refreshes its index, so no
// entry is racily clean, as in a checkout in use.
func (f *fixture) age() {
	f.t.Helper()
	hour := time.Now().Add(-time.Hour)
	filepath.Walk(f.dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && !strings.Contains(p, "/.git/") {
			os.Chtimes(p, hour, hour)
		}
		return nil
	})
	f.mustGit(f.dir, "update-index", "-q", "--refresh")
}

// LFS paths are vouched for only when Git LFS's own smudge would run here.
func TestLFSSmudgeMustBeActive(t *testing.T) {
	needClones(t)
	ctx := context.Background()
	for name, c := range map[string]struct {
		config, env [2]string
		lfsconfig   bool
		want        bool
	}{
		"as git lfs install writes it":   {want: true},
		"a smudge that is not git-lfs":   {config: [2]string{"filter.lfs.smudge", "cat"}},
		"the smudge skipped by config":   {config: [2]string{"filter.lfs.smudge", "git-lfs smudge --skip -- %f"}},
		"GIT_LFS_SKIP_SMUDGE":            {env: [2]string{"GIT_LFS_SKIP_SMUDGE", "1"}},
		"a fetch exclusion":              {config: [2]string{"lfs.fetchexclude", "assets/**"}},
		"a relocated store":              {config: [2]string{"lfs.storage", "/elsewhere"}},
		"a .lfsconfig in the target":     {lfsconfig: true},
		"process wins over smudge":       {config: [2]string{"filter.lfs.process", "my-lfs filter-process"}},
		"git lfs install's process form": {config: [2]string{"filter.lfs.process", "git-lfs filter-process"}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			lfsFake(t, f)
			if c.config[0] != "" {
				f.mustGit(f.dir, "config", c.config[0], c.config[1])
			}
			if c.env[0] != "" {
				t.Setenv(c.env[0], c.env[1])
			}
			dst := &tree{blobs: map[string]blob{}}
			if c.lfsconfig {
				dst.blobs[".lfsconfig"] = blob{mode: "100644"}
			}
			ren, err := checkoutConfig(ctx, f.dir, f.r.common, dst)
			if err != nil || ren.lfs != c.want {
				t.Fatalf("lfs %v (%v), want %v", ren.lfs, err, c.want)
			}
		})
	}
}

// reconcile removes what the target lacks inside a directory cloned whole and
// gives directories Git's mode.
func TestReconcileRemovesWhatTheTargetLacks(t *testing.T) {
	dest := t.TempDir()
	write(t, filepath.Join(dest, "d", "keep.txt"), "k", 0o644)
	write(t, filepath.Join(dest, "d", "stray.txt"), "s", 0o644)
	write(t, filepath.Join(dest, "d", "sub", "stray"), "s", 0o644)
	write(t, filepath.Join(dest, "d", "wasdir", "x"), "s", 0o644)
	if err := os.Chmod(filepath.Join(dest, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := &tree{
		blobs: map[string]blob{"d/keep.txt": {mode: "100644"}, "d/wasdir": {mode: "100644"}},
		trees: map[string]string{"d": "x"},
		links: map[string]bool{},
	}
	umask, err := probeUmask(context.Background(), dest)
	if err != nil {
		t.Fatal(err)
	}
	files, err := reconcile(dest, dst, plan{dirs: []string{"d"}}, umask)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{"d/keep.txt"}) {
		t.Fatalf("candidates %v", files)
	}
	for _, gone := range []string{"d/stray.txt", "d/sub", "d/wasdir"} {
		if _, err := os.Lstat(filepath.Join(dest, gone)); err == nil {
			t.Errorf("%s survived", gone)
		}
	}
	if info, _ := os.Stat(filepath.Join(dest, "d")); info.Mode().Perm() != 0o777&^os.FileMode(umask) {
		t.Errorf("directory mode %v", info.Mode().Perm())
	}
}

// An access control list inherited from above the checkout reaches every
// file Git writes; a clone cannot take it, so creation does not clone there.
func TestInheritedACLsAreNotCloned(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	if err := os.MkdirAll(f.r.root, 0o755); err != nil {
		t.Fatal(err)
	}
	f.mustRun("chmod", "+a", "group:everyone allow read,file_inherit,directory_inherit", f.r.root)
	f.traced()
	plain, cloned := f.plainAndCloned("acl", "main")
	if strings.Contains(f.log.String(), "gwt: cow: clone") {
		t.Fatalf("cloned under an inherited ACL:\n%s", f.log.String())
	}
	acl := func(dir string) string {
		out := f.mustRun("ls", "-le", filepath.Join(dir, "deep", "d0", "f0.txt"))
		_, entries, _ := strings.Cut(out, "\n")
		return entries
	}
	if acl(plain) == "" || acl(cloned) != acl(plain) {
		t.Fatalf("ACL %q, plain %q", acl(cloned), acl(plain))
	}
}

func (f *fixture) mustRun(name string, args ...string) string {
	f.t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}

// Below cloneMinFiles creation is plain Git's, untouched.
func TestSmallCheckoutsAreNotCloned(t *testing.T) {
	if !cloneSupported {
		t.Skip()
	}
	f := setup(t)
	f.fileTree()
	f.traced()
	f.create(CreateOptions{Branch: "small", Base: "main"})
	if strings.Contains(f.log.String(), "gwt: cow:") {
		t.Fatalf("cloned a %d-entry checkout:\n%s", f.r.indexEntries(), f.log.String())
	}
	if n := f.r.indexEntries(); n != 43 {
		t.Fatalf("index entries %d, want 43", n)
	}
}
