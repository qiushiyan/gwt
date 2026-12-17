//go:build darwin

package worktree

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The clone path's one promise: a worktree equals what plain creation makes
// of the same commit, in bytes, modes, flags and extended attributes, and
// creation succeeds, fails and runs hooks where plain creation does. Each
// test builds a main checkout in the shape that once broke it and compares
// the clone-made worktree with a plain one; where cloning is meant to run,
// it also checks that a large file really shares its blocks.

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

// cloning has creation take the clone path at any size, or never.
func (f *fixture) cloning(on bool) {
	cloneMinFiles = math.MaxInt
	if on {
		cloneMinFiles = 0
	}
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

func (f *fixture) traced() {
	f.t.Helper()
	cloneTrace = &f.log
	f.t.Cleanup(func() { cloneTrace = nil })
}

func (f *fixture) cloned() bool { return strings.Contains(f.log.String(), "gwt: cow: clone ") }

// privateSize is how many bytes of path's data no clone shares (APFS's
// ATTR_CMNEXT_PRIVATESIZE).
func privateSize(t *testing.T, path string) int64 {
	t.Helper()
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS, Forkattr: 0x8}
	p, err := unix.BytePtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf [64]byte
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unix.FSOPT_NOFOLLOW|unix.FSOPT_ATTR_CMN_EXTENDED), 0)
	if errno != 0 || binary.NativeEndian.Uint32(buf[20:24])&0x8 == 0 {
		t.Fatalf("getattrlist %s: %v", path, errno)
	}
	return int64(binary.NativeEndian.Uint64(buf[24:32]))
}

// shares checks the clone-made worktree's copy of rel shares every block,
// where plain creation's owns its own: the clone path ran and its clones
// survived Git's checkout.
func (f *fixture) shares(plain, cloned, rel string) {
	f.t.Helper()
	if n := privateSize(f.t, filepath.Join(cloned, rel)); n != 0 {
		f.t.Errorf("%s: %d private bytes in the clone-made worktree, want 0\n%s", rel, n, f.log.String())
	}
	if plain != "" && privateSize(f.t, filepath.Join(plain, rel)) == 0 {
		f.t.Errorf("%s: plain creation's copy shares its blocks; the check proves nothing", rel)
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
		names, err := xattrs(path)
		if err != nil {
			return err
		}
		slices.Sort(names)
		var attrs []string
		for _, n := range names {
			if n == provenance {
				attrs = append(attrs, n)
				continue
			}
			size, err := unix.Lgetxattr(path, n, nil)
			if err != nil {
				return err
			}
			buf := make([]byte, size)
			if _, err := unix.Lgetxattr(path, n, buf); err != nil {
				return err
			}
			attrs = append(attrs, n+"="+hex.EncodeToString(buf))
		}
		desc := fmt.Sprintf("%v flags=%x %v", info.Mode(), fileFlags(&st), attrs)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			desc += " -> " + target
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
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

// big is a file large enough that APFS shares its blocks visibly, with no
// newline, so an end-of-line conversion leaves it as it is.
var big = strings.Repeat("abcdefgh", 8192)

// fileTree commits enough files under nested directories that whole
// directories clone, a large file, an executable and a symlink: 43 regular
// files.
func (f *fixture) fileTree() {
	f.t.Helper()
	for i := range 40 {
		write(f.t, filepath.Join(f.dir, "deep", fmt.Sprintf("d%d", i%4), fmt.Sprintf("f%d.txt", i)), fmt.Sprintf("line %d\nmore\n", i), 0o644)
	}
	write(f.t, filepath.Join(f.dir, "deep", "d0", "big.bin"), big, 0o644)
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

func (f *fixture) mustRun(name string, args ...string) string {
	f.t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}

func TestClonedWorktreeEqualsPlain(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	f.traced()
	plain, cloned := f.plainAndCloned("same", "main")
	sameShape(t, plain, cloned)
	f.shares(plain, cloned, "deep/d0/big.bin")
	if !strings.Contains(f.log.String(), "verify 43 of 43") {
		t.Fatalf("expected every regular file vouched for:\n%s", f.log.String())
	}
	if out := f.mustGit(cloned, "status", "--porcelain"); out != "" {
		t.Fatalf("status: %q", out)
	}
	if strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), "\nlocked") {
		t.Fatal("a created worktree stayed locked")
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
	f.traced()
	plain, cloned := f.plainAndCloned("older", target)
	sameShape(t, plain, cloned)
	f.shares(plain, cloned, "deep/d0/big.bin")
	// deep's tree differs between the commits, yet it cloned whole, beside bin.
	f.planned(2)
}

// planned checks how many directories creation cloned whole.
func (f *fixture) planned(dirs int) {
	f.t.Helper()
	if want := fmt.Sprintf("gwt: cow: clone %d dirs ", dirs); !strings.Contains(f.log.String(), want) {
		f.t.Fatalf("want %q:\n%s", want, f.log.String())
	}
}

// Nothing of the main checkout's own reaches the clone: unstaged and staged
// edits of the same length as the committed file (so only the hash tells),
// an untracked file and an ignored directory.
func TestClonedWorktreeLeavesMainsDirtBehind(t *testing.T) {
	needClones(t)
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitignore"), "ignored/\n", 0o644)
	f.fileTree()
	write(t, filepath.Join(f.dir, "deep", "d0", "f0.txt"), "LINE 0\nmore\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d1", "f1.txt"), "LINE 1\nmore\n", 0o644)
	f.mustGit(f.dir, "add", "deep/d1/f1.txt")
	write(t, filepath.Join(f.dir, "deep", "d2", "untracked.txt"), "mine\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d3", "ignored", "x"), "mine\n", 0o644)
	f.traced()
	plain, cloned := f.plainAndCloned("dirty", "main")
	sameShape(t, plain, cloned)
	f.shares(plain, cloned, "deep/d0/big.bin")
	// Untracked and ignored paths keep their directories from cloning whole;
	// dirty tracked files do not, since their clones fail the hash.
	f.planned(3) // bin, deep/d0, deep/d1
}

// Git writes a file afresh only when its blob changes, so the main checkout can
// hold bytes rendered under attributes the target no longer has. The target's
// attributes decide, read as Git's convert_attrs reads them.
func TestClonedWorktreeFollowsTheTargetsAttributes(t *testing.T) {
	needClones(t)
	for name, c := range map[string]struct {
		mainAttrs, targetAttrs, info string
		dirtyAttrs, ident, shared    bool
	}{
		"the target asks for CRLF":               {targetAttrs: "deep/** text eol=crlf\n"},
		"the target drops CRLF":                  {mainAttrs: "deep/** text eol=crlf\n", targetAttrs: "deep/** text eol=lf\n", shared: true},
		"info/attributes asks for CRLF":          {info: "deep/** text eol=crlf\n"},
		"the target adds an ident":               {targetAttrs: "deep/** ident\n", ident: true},
		"main's attributes are unstaged":         {dirtyAttrs: true, shared: true},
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
			if c.ident {
				write(t, filepath.Join(f.dir, "deep", "d1", "f1.txt"), "$Id$\n", 0o644)
				f.commitAll("an ident keyword")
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
			f.traced()
			plain, cloned := f.plainAndCloned("attrs", "main")
			sameShape(t, plain, cloned)
			if !f.cloned() {
				t.Fatalf("did not clone:\n%s", f.log.String())
			}
			if c.shared {
				f.shares(plain, cloned, "deep/d0/big.bin")
			}
		})
	}
}

// check-attr reads the target commit's .gitattributes, not whatever the new
// checkout holds while it is being filled (a clone of the source's).
func TestClassifyReadsTheTargetsAttributes(t *testing.T) {
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitattributes"), "*.txt eol=crlf\n", 0o644)
	write(t, filepath.Join(f.dir, "a.txt"), "a\n", 0o644)
	f.commitAll("attributes")
	// Both the file and the index say otherwise; check-attr falls back to the
	// index where the file is missing.
	write(t, filepath.Join(f.dir, ".gitattributes"), "", 0o644)
	f.mustGit(f.dir, "add", ".gitattributes")
	conv, _, err := rendering{}.classify(context.Background(), f.dir, f.mustGit(f.dir, "rev-parse", "HEAD"), []string{"a.txt"})
	if err != nil || conv[0] != other {
		t.Fatalf("a.txt: %v %v, want other", conv, err)
	}
}

// Configuration that turns text into CRLF, ignores ctime, writes another
// index format, conditions configuration on the branch, names a filter driver
// as check-attr prints a state, runs a smudge gwt does not know, or replaces
// objects is not reproduced: those creations are plain from the start.
func TestClonedWorktreeRefusesConfigItCannotReproduce(t *testing.T) {
	needClones(t)
	for name, kv := range map[string][2]string{
		"autocrlf TRUE":                {"core.autocrlf", "TRUE"},
		"autocrlf 1":                   {"core.autocrlf", "1"},
		"autocrlf yes":                 {"core.autocrlf", "yes"},
		"eol CRLF":                     {"core.eol", "CRLF"},
		"trustctime off":               {"core.trustctime", "off"},
		"checkStat minimal":            {"core.checkStat", "minimal"},
		"index version 4":              {"index.version", "4"},
		"manyFiles":                    {"feature.manyFiles", "true"},
		"ignoreStat":                   {"core.ignoreStat", "true"},
		"a driver named unspecified":   {"filter.unspecified.smudge", "false"},
		"a driver named unset":         {"filter.unset.smudge", "cat"},
		"a custom smudge":              {"filter.stamp.smudge", "cat"},
		"a command under the lfs name": {"filter.lfs.smudge", "git-lfs version >/dev/null; cat"},
		"GIT_INDEX_VERSION":            {"env", "GIT_INDEX_VERSION=4"},
		"autocrlf input still clones?": {"core.autocrlf", "input"},
		"a bare autocrlf key":          {"core.autocrlf", ""},
		"a replace ref":                {"replace", ""},
		"a sparse checkout":            {"sparse", ""},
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
			case kv[0] == "sparse":
				f.mustGit(f.dir, "sparse-checkout", "set", "deep/d0")
			case kv[0] == "env":
				name, value, _ := strings.Cut(kv[1], "=")
				t.Setenv(name, value)
			case kv[1] == "":
				data, _ := os.ReadFile(filepath.Join(f.r.common, "config"))
				write(t, filepath.Join(f.r.common, "config"), string(data)+"[core]\n\tautocrlf\n", 0o644)
			default:
				f.mustGit(f.dir, "config", kv[0], kv[1])
			}
			f.traced()
			plain, cloned := f.plainAndCloned("config", "main")
			sameShape(t, plain, cloned)
			if want := kv[1] == "input"; f.cloned() != want {
				t.Fatalf("cloning %v, want %v:\n%s", f.cloned(), want, f.log.String())
			}
			// Refused before registering, without a warning.
			if strings.Contains(f.log.String(), "warning") || kv[1] != "input" && strings.Contains(f.log.String(), "worktree add --no-checkout") {
				t.Fatalf("log:\n%s", f.log.String())
			}
		})
	}
}

// A custom smudge filter refuses cloning, so a failing one fails creation
// exactly as plain creation does: nothing left, the branch kept, and an
// unrelated registration whose checkout is missing untouched. One that would
// succeed on a second try still fails, since Git runs it once.
func TestClonedWorktreeFailsWhereGitFails(t *testing.T) {
	needClones(t)
	for name, smudge := range map[string]string{
		"always":    "false",
		"only once": `sh -c 'if [ -e "$0" ]; then cat; else touch "$0"; exit 1; fi' "$GWT_TEST_MARK"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.fileTree()
			other := f.create(CreateOptions{Branch: "elsewhere", Base: "main"})
			aside := other.Path + ".aside"
			if err := os.Rename(other.Path, aside); err != nil {
				t.Fatal(err)
			}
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
			list := f.mustGit(f.dir, "worktree", "list", "--porcelain")
			if f.exists(dest) || strings.Contains(list, dest) {
				t.Fatalf("left %s or its registration behind", dest)
			}
			if !f.hasRef("refs/heads/broken") {
				t.Fatal("removed the branch, which Git keeps")
			}
			if !strings.Contains(list, other.Path) {
				t.Fatal("pruned an unrelated registration")
			}
		})
	}
}

// The rollback and the fallback, reached the way a real failure reaches
// them: populating fails after the clones are in, and the worktree, locked
// while it is built, is emptied and checked out plainly, with a warning.
func TestClonedWorktreeRecoversFromAFailedPopulate(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	var locked bool
	cloneFault = func(dest string) error {
		locked = strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), "locked initializing")
		return errors.New("injected")
	}
	t.Cleanup(func() { cloneFault = nil })
	plain, cloned := f.plainAndCloned("recovered", "main")
	sameShape(t, plain, cloned)
	if !locked {
		t.Fatal("the worktree was not locked while it was built")
	}
	if !strings.Contains(f.log.String(), "gwt: warning: cloning from") || !strings.Contains(f.log.String(), "injected") {
		t.Fatalf("no warning:\n%s", f.log.String())
	}
	if n := privateSize(t, filepath.Join(cloned, "deep", "d0", "big.bin")); n == 0 {
		t.Fatal("a clone survived the fallback")
	}
}

// A failing post-checkout leaves the worktree, its registration and branch,
// as Git does, on both paths.
func TestClonedWorktreeKeepsItAfterAFailingHook(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	write(t, filepath.Join(f.r.common, "hooks", "post-checkout"), "#!/bin/sh\nexit 3\n", 0o755)
	for _, cow := range []bool{false, true} {
		f.cloning(cow)
		branch := fmt.Sprintf("hooked-%v", cow)
		_, err := f.r.Create(context.Background(), CreateOptions{Branch: branch, Base: "main", NonInteractive: true})
		dest := filepath.Join(f.r.root, branch)
		if err == nil || !f.exists(dest) || !f.hasRef("refs/heads/"+branch) || !strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), dest) {
			t.Fatalf("cloning %v: %v", cow, err)
		}
	}
}

// A clone carries its source's permissions, BSD flags and extended
// attributes; Git's write carries the umask's, none, and only macOS's
// provenance mark. An immutable entry, file or symlink, must not stop Git
// overwriting or gwt removing what it does not keep.
func TestClonedWorktreeHasGitsMetadata(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	write(t, filepath.Join(f.dir, "deep", "d3", "only-main", "x.txt"), "x\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d3", "f3.txt"), "changed on main\n", 0o644)
	write(t, filepath.Join(f.dir, "deep", "d1", "becomes-link"), "a file on main\n", 0o644)
	f.commitAll("main only")
	f.mustGit(f.dir, "checkout", "-q", "-b", "target", "HEAD~1")
	os.Remove(filepath.Join(f.dir, "deep", "d1", "becomes-link"))
	if err := os.Symlink("f1.txt", filepath.Join(f.dir, "deep", "d1", "becomes-link")); err != nil {
		t.Fatal(err)
	}
	f.commitAll("a symlink where main has a file")
	target := f.mustGit(f.dir, "rev-parse", "HEAD")
	f.mustGit(f.dir, "checkout", "-q", "main")
	deep := filepath.Join(f.dir, "deep")
	for _, c := range []struct {
		path string
		do   func(string) error
	}{
		{filepath.Join(deep, "d0", "f0.txt"), func(p string) error { return os.Chmod(p, 0o600) }},
		{filepath.Join(deep, "d1"), func(p string) error { return os.Chmod(p, 0o700) }},
		{filepath.Join(deep, "d2", "f2.txt"), func(p string) error { return unix.Setxattr(p, "user.gwt-test", []byte(strings.Repeat("v", 2048)), 0) }},
		{filepath.Join(deep, "d3"), func(p string) error { return unix.Setxattr(p, "user.gwt-test", []byte("mine"), 0) }},
		{filepath.Join(deep, "d0", "f4.txt"), func(p string) error { return unix.Chflags(p, unix.UF_HIDDEN) }},
		{filepath.Join(deep, "d1", "f1.txt"), func(p string) error { return unix.Chflags(p, unix.UF_NODUMP) }},
		{filepath.Join(deep, "d2"), func(p string) error { return unix.Chflags(p, unix.UF_HIDDEN) }},
		{filepath.Join(deep, "d2", "f6.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(deep, "d3", "f3.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(deep, "d3", "only-main", "x.txt"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(deep, "d1", "becomes-link"), func(p string) error { return unix.Chflags(p, unix.UF_IMMUTABLE) }},
		{filepath.Join(f.dir, "bin", "alias"), func(p string) error { return clearFlagsTo(p, unix.UF_IMMUTABLE) }},
	} {
		if err := c.do(c.path); err != nil {
			t.Fatal(c.path, err)
		}
		t.Cleanup(func() { clearFlags(c.path) })
	}
	f.mustGit(f.dir, "update-index", "-q", "--refresh")
	plain, cloned := f.plainAndCloned("meta", "main")
	sameShape(t, plain, cloned)
	f.shares(plain, cloned, "deep/d0/big.bin")
	plain, cloned = f.plainAndCloned("meta-older", target)
	sameShape(t, plain, cloned)
}

// shape compares extended attribute values whole, however large.
func TestShapeSeesLargeXattrs(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for i, dir := range []string{a, b} {
		write(t, filepath.Join(dir, "f"), "x", 0o644)
		value := []byte(strings.Repeat("v", 2048))
		value[2000] = byte('0' + i)
		if err := unix.Setxattr(filepath.Join(dir, "f"), "user.gwt-test", value, 0); err != nil {
			t.Fatal(err)
		}
	}
	if shape(t, a)["f"] == shape(t, b)["f"] {
		t.Fatal("two different 2,048-byte values compared equal")
	}
}

// clearFlagsTo sets path's own BSD flags, not a symlink's target's.
func clearFlagsTo(path string, flags uint32) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	return unix.Setattrlist(path, &attrs, binary.NativeEndian.AppendUint32(nil, flags), unix.FSOPT_NOFOLLOW)
}

// normalize never follows a symlink: one where a file belongs is refused
// before anything changes, so its target's mode stays.
func TestNormalizeRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	write(t, outside, "x", 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := normalize(link, false, 0o644, true); !errors.Is(err, errWrongType) {
		t.Fatalf("normalize a symlink: %v", err)
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0o600 {
		t.Fatalf("the target's mode changed to %v", info.Mode().Perm())
	}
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
	f.shares(plain, cloned, "deep/d0/big.bin")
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
	// LFS's own filter is the one gwt clones beside; a stand-in records its view.
	bin := filepath.Join(f.home, "bin")
	write(t, filepath.Join(bin, "git-lfs"), `#!/bin/sh
echo "filter $(env | grep -o "^GIT_[A-Z_]*" | sort | tr "\n" " ")" >> "`+logFile+`"
cat
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(t, filepath.Join(f.r.common, "info", "attributes"), "top.txt filter=lfs\n", 0o644)
	f.mustGit(f.dir, "config", "filter.lfs.smudge", "git-lfs smudge -- %f")
	f.mustGit(f.dir, "config", "filter.lfs.clean", "cat")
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
	// The one difference cow.go names: `git hook run` exports GIT_DIR, the new
	// worktree's, where `git worktree add` unsets it for post-checkout.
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

// A relative core.hooksPath names the caller's worktree: plain creation runs
// the hook the caller has there, which the new worktree may lack (planlab's
// .githooks/post-checkout is ignored), and so does the clone path.
func TestClonedWorktreeRunsTheCallersHook(t *testing.T) {
	needClones(t)
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitignore"), ".hooks/\n", 0o644)
	f.fileTree()
	logFile := filepath.Join(f.home, "hook.log")
	write(t, filepath.Join(f.dir, ".hooks", "post-checkout"), "#!/bin/sh\necho \"ran in $(pwd -P) hooksPath $(git config --get core.hooksPath)\" >> \""+logFile+"\"\n", 0o755)
	f.mustGit(f.dir, "config", "core.hooksPath", ".hooks")
	f.traced()
	plain, cloned := f.plainAndCloned("relative-hooks", "main")
	data, _ := os.ReadFile(logFile)
	// The hook sees the path it was found by: relative under plain creation,
	// the caller's absolute one under cloning (cow.go names the difference).
	want := "ran in " + canonical(plain) + " hooksPath .hooks\n" +
		"ran in " + canonical(cloned) + " hooksPath " + canonical(filepath.Join(f.dir, ".hooks")) + "\n"
	if string(data) != want {
		t.Fatalf("hook runs:\n%s\nwant:\n%s", data, want)
	}
	if !f.cloned() {
		t.Fatal("did not clone")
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
	f.traced()
	// Creation and the edit fit in one second, which is when the edit would
	// otherwise go unseen.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	x := f.create(CreateOptions{Branch: "edit", Base: "main"})
	f.shares("", x.Path, "deep/d0/big.bin")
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

// Configuration can depend on the worktree: an include conditioned on the
// branch or the Git directory can reach the new worktree and not the caller.
// The clone path compares the new worktree's own configuration and, where it
// differs, has Git write the whole checkout, here as CRLF text.
func TestClonedWorktreeReadsTheNewWorktreesConfig(t *testing.T) {
	needClones(t)
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitattributes"), "deep/** text\n", 0o644)
	f.fileTree()
	write(t, filepath.Join(f.home, "crlf.gitconfig"), "[core]\n\tautocrlf = true\n", 0o644)
	f.mustGit(f.dir, "config", "includeIf.onbranch:conditional*.path", filepath.Join(f.home, "crlf.gitconfig"))
	f.traced()
	plain, cloned := f.plainAndCloned("conditional", "main")
	sameShape(t, plain, cloned)
	if data, _ := os.ReadFile(filepath.Join(plain, "deep", "d0", "f0.txt")); !strings.Contains(string(data), "\r\n") {
		t.Fatalf("the fixture no longer converts: %q", data)
	}
	if !strings.Contains(f.log.String(), "configuration differs") {
		t.Fatalf("no fallback:\n%s", f.log.String())
	}
}

// A linked worktree already at the commit is the closer source: a branch
// stacked on it clones its files, its own changes included.
func TestStackedCreationClonesFromTheCaller(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	caller := f.create(CreateOptions{Branch: "caller", Base: "main"})
	write(t, filepath.Join(caller.Path, "deep", "d2", "stack.bin"), strings.Repeat("stacked!", 8192), 0o644)
	f.mustGit(caller.Path, "add", "-A")
	f.mustGit(caller.Path, "commit", "-qm", "caller work")
	r, err := Open(context.Background(), caller.Path, f.home, &f.log)
	if err != nil {
		t.Fatal(err)
	}
	stacked, err := r.Create(context.Background(), CreateOptions{Branch: "stacked", NonInteractive: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := privateSize(t, filepath.Join(stacked.Path, "deep", "d2", "stack.bin")); n != 0 {
		t.Fatalf("the caller's change was written afresh (%d private bytes), not cloned from the caller", n)
	}
}

// A submodule's path is Git's alone: plain creation leaves it an empty
// directory, and so does the clone path, which clones everything around it.
func TestClonedWorktreeLeavesSubmodulesToGit(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	// Main holds the submodule checked out, a repository of its own.
	sub := filepath.Join(f.dir, "deep", "d0", "sub")
	f.mustGit(f.home, "init", "-q", "-b", "main", sub)
	write(t, filepath.Join(sub, "inner.txt"), strings.Repeat("inner", 4096), 0o644)
	f.mustGit(sub, "add", "-A")
	f.mustGit(sub, "commit", "-qm", "inner")
	f.mustGit(f.dir, "update-index", "--add", "--cacheinfo", "160000,"+f.mustGit(sub, "rev-parse", "HEAD")+",deep/d0/sub")
	f.mustGit(f.dir, "commit", "-qm", "a submodule")
	f.traced()
	plain, cloned := f.plainAndCloned("submodule", "main")
	sameShape(t, plain, cloned)
	// deep and deep/d0 hold the submodule, so they are not cloned whole.
	f.planned(4) // bin, deep/d1, deep/d2, deep/d3
}

// /bin/ls reads the ACL probe: a GNU ls first on PATH, which lacks -e, does not
// stop cloning.
func TestCloningIgnoresAnotherLsOnPath(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	bin := filepath.Join(f.home, "bin")
	write(t, filepath.Join(bin, "ls"), "#!/bin/sh\nexit 2\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.traced()
	f.create(CreateOptions{Branch: "gnu-ls", Base: "main"})
	if !f.cloned() {
		t.Fatalf("did not clone:\n%s", f.log.String())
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
		if got := c.r.decide("assets/a.bin", c.attrs); got != c.want {
			t.Errorf("%+v %v: %v, want %v", c.r, c.attrs, got, c.want)
		}
	}
	// A path an excluded path occurs in, in any case, is Git's to smudge.
	excluding := rendering{lfs: true, exclude: []string{"assets/fonts"}}
	for path, want := range map[string]conversion{
		"assets/fonts/a.woff2":     other,
		"Assets/Fonts/a.woff2":     other,
		"vendor/assets/fonts/x":    other,
		"assets/fonts-old/a.woff2": other,
		"assets/images/a.png":      lfsSmudge,
		"fonts/a.woff2":            lfsSmudge,
	} {
		if got := excluding.decide(path, base("filter", "lfs", "text", "unset")); got != want {
			t.Errorf("%s under %v: %v, want %v", path, excluding.exclude, got, want)
		}
	}
}

// A target .lfsconfig keeps the store in use only when what it sets cannot
// change a smudge from the store, and its exclusions are literal paths.
func TestLFSExclusions(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  map[string][]string
		want []string // nil: refused
	}{
		"none":                       {cfg: nil, want: []string{}},
		"a literal directory":        {cfg: map[string][]string{"lfs.fetchexclude": {"playgrounds/font-studio"}}, want: []string{"playgrounds/font-studio"}},
		"a list, spaced and slashed": {cfg: map[string][]string{"lfs.fetchexclude": {" /Docs/Big/ , media"}}, want: []string{"docs/big", "media"}},
		"the remote's location":      {cfg: map[string][]string{"lfs.url": {"https://x"}, "remote.origin.lfsurl": {"https://y"}}, want: []string{}},
		"a glob":                     {cfg: map[string][]string{"lfs.fetchexclude": {"assets/**"}}},
		"a character class":          {cfg: map[string][]string{"lfs.fetchexclude": {"a[bc]"}}},
		"a dot segment":              {cfg: map[string][]string{"lfs.fetchexclude": {"a/../b"}}},
		"an empty entry":             {cfg: map[string][]string{"lfs.fetchexclude": {"a,,b"}}},
		"beyond ASCII":               {cfg: map[string][]string{"lfs.fetchexclude": {"médias"}}},
		"an inclusion":               {cfg: map[string][]string{"lfs.fetchinclude": {"assets"}}},
		"a relocated store":          {cfg: map[string][]string{"lfs.storage": {"/elsewhere"}}},
		"an include":                 {cfg: map[string][]string{"include.path": {"other"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, why := lfsExclusions(c.cfg)
			if c.want == nil {
				if why == "" {
					t.Fatalf("accepted %v as %v", c.cfg, got)
				}
				return
			}
			slices.Sort(got)
			if why != "" || !slices.Equal(append([]string{}, got...), c.want) {
				t.Fatalf("got %v (refused: %q), want %v", got, why, c.want)
			}
		})
	}
}

func TestParsePointer(t *testing.T) {
	oid := strings.Repeat("ab", 32)
	for text, want := range map[string]string{
		"version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize 12\n":                               oid,
		"version https://git-lfs.github.com/spec/v1\next-0-foo sha256:" + oid + "\noid sha256:" + oid + "\nsize 12\n": "",
		"version https://git-lfs.github.com/spec/v1\noid sha256:zz\nsize 12\n":                                        "",
		"version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize 12\nzz-key value\n":                 "",
		"not a pointer\n": "",
	} {
		if got, _ := parsePointer([]byte(text)); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// lfsFake is a stand-in git-lfs on PATH, configured as `git lfs install`
// writes the smudge command: smudge reads the object the pointer names from
// the local store, clean stores content and prints its pointer (passing a
// pointer through, as git-lfs does).
func lfsFake(t *testing.T, f *fixture) {
	t.Helper()
	bin := filepath.Join(f.home, "bin")
	write(t, filepath.Join(bin, "git-lfs"), `#!/bin/sh
store="$(git rev-parse --path-format=absolute --git-common-dir)/lfs/objects"
case "$1" in
smudge)
	ptr=$(cat)
	# A fetch exclusion leaves the pointer, object in the store or not, as
	# git-lfs 3.8.1 does; read from the checkout's .lfsconfig, else HEAD's.
	ex=$(git config -f .lfsconfig lfs.fetchexclude 2>/dev/null || git config --blob HEAD:.lfsconfig lfs.fetchexclude 2>/dev/null)
	if [ -n "$ex" ]; then case "$3" in "$ex"|"$ex"/*) printf '%s\n' "$ptr"; exit 0 ;; esac; fi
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
	mkdir -p "$d"; [ -f "$d/$oid" ] || cp "$t" "$d/$oid"   # git-lfs keeps an object it has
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
		write(t, filepath.Join(f.dir, "assets", fmt.Sprintf("a%d.bin", i)), strings.Repeat(fmt.Sprint(i), 16384), 0o644)
	}
	f.fileTree() // 43 + .gitattributes + 5 assets = 49 regular files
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
	if !strings.Contains(f.log.String(), "verify 44 of 44") || !strings.Contains(f.log.String(), "lfs 5 of 5") {
		t.Fatalf("expected every file vouched for, the LFS ones from the store:\n%s", f.log.String())
	}
	f.shares(plain, cloned, "assets/a0.bin")
}

// A path the target's .lfsconfig excludes is its pointer in a plain checkout,
// though the store holds its object, so creation leaves it to Git's smudge
// and clones the other LFS files from the store.
func TestClonedLFSLeavesExcludedPathsToGit(t *testing.T) {
	needClones(t)
	f := setup(t)
	lfsFake(t, f)
	write(t, filepath.Join(f.dir, ".lfsconfig"), "[lfs]\n\tfetchexclude = assets/a1.bin\n", 0o644)
	f.commitAll("exclude one asset")
	f.age()
	f.traced()
	plain, cloned := f.plainAndCloned("excluded", "main")
	sameShape(t, plain, cloned)
	if !strings.Contains(f.log.String(), "lfs 4 of 4") {
		t.Fatalf("expected the four other LFS files from the store:\n%s", f.log.String())
	}
	if data, _ := os.ReadFile(filepath.Join(cloned, "assets", "a1.bin")); !strings.HasPrefix(string(data), "version https://git-lfs") {
		t.Fatalf("the excluded file is not its pointer: %.40q", data)
	}
	f.shares(plain, cloned, "assets/a2.bin")
}

// A setting that keeps the store out costs every creation the smudge of each
// LFS file and changes nothing else, so creation names it; an exclusion the
// store survives says nothing.
func TestClonedLFSSaysWhatKeepsTheStoreOut(t *testing.T) {
	needClones(t)
	for exclusion, want := range map[string]string{
		"assets/a*.bin": `gwt: 5 LFS files left to Git's smudge, not cloned from the store: the target's .lfsconfig excludes "assets/a*.bin", which is not a literal path`,
		"assets/a1.bin": "",
	} {
		t.Run(exclusion, func(t *testing.T) {
			f := setup(t)
			lfsFake(t, f)
			write(t, filepath.Join(f.dir, ".lfsconfig"), "[lfs]\n\tfetchexclude = "+exclusion+"\n", 0o644)
			f.commitAll("exclude assets")
			f.age()
			plain, cloned := f.plainAndCloned("notice", "main")
			sameShape(t, plain, cloned)
			got := ""
			for line := range strings.SplitSeq(f.log.String(), "\n") {
				if strings.Contains(line, "LFS files left") {
					got = line
				}
			}
			if got != want {
				t.Fatalf("notice %q, want %q", got, want)
			}
		})
	}
}

// An object missing from the local store makes Git LFS's smudge fail, so plain
// creation fails, and the clone path must too. Preparing the clone must not
// run main's clean filter, which would store the object again: here main's
// entries are racily clean, as right after a checkout, and the object stays
// missing.
func TestClonedLFSNeedsTheObjectLocally(t *testing.T) {
	needClones(t)
	for _, aged := range []bool{true, false} {
		t.Run(fmt.Sprintf("aged %v", aged), func(t *testing.T) {
			f := setup(t)
			lfsFake(t, f)
			if aged {
				f.age()
			}
			other := f.create(CreateOptions{Branch: "elsewhere", Base: "main"})
			if err := os.Rename(other.Path, other.Path+".aside"); err != nil {
				t.Fatal(err)
			}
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
				t.Fatal("the object came back")
			}
			if !strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), other.Path) {
				t.Fatal("the rollback pruned an unrelated registration")
			}
		})
	}
}

// An object the smudge cannot read fails plain creation, and the clone path;
// one whose bytes are wrong, or whose size is, is what both write, since the
// smudge copies the store's file as it is. One that is a symlink is left to
// the smudge, and nothing outside the checkout changes.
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
	for name, content := range map[string]string{
		"corrupt":    strings.Repeat("X", 16384),
		"wrong size": "short",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			lfsFake(t, f)
			f.age()
			if err := os.WriteFile(lfsObject(t, f, "assets/a3.bin"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			plain, cloned := f.plainAndCloned("store", "main")
			sameShape(t, plain, cloned)
			f.shares(plain, cloned, "assets/a4.bin")
		})
	}
	t.Run("symlinked", func(t *testing.T) {
		f := setup(t)
		lfsFake(t, f)
		f.age()
		object := lfsObject(t, f, "assets/a3.bin")
		outside := filepath.Join(f.home, "outside-object")
		data, _ := os.ReadFile(object)
		write(t, outside, string(data), 0o600)
		os.Remove(object)
		if err := os.Symlink(outside, object); err != nil {
			t.Fatal(err)
		}
		plain, cloned := f.plainAndCloned("symlinked", "main")
		sameShape(t, plain, cloned)
		if info, _ := os.Stat(outside); info.Mode().Perm() != 0o600 {
			t.Fatalf("creation changed a file outside the checkout to %v", info.Mode().Perm())
		}
	})
	t.Run("a large blob under the rule", func(t *testing.T) {
		f := setup(t)
		write(t, filepath.Join(f.dir, "assets", "early.bin"), strings.Repeat("e", 64<<10), 0o644)
		f.commitAll("committed before the LFS rule")
		lfsFake(t, f)
		plain, cloned := f.plainAndCloned("early", "main")
		sameShape(t, plain, cloned)
	})
}

// LFS paths are vouched for only when Git LFS's own smudge would run here.
func TestLFSSmudgeMustBeActive(t *testing.T) {
	needClones(t)
	ctx := context.Background()
	for name, c := range map[string]struct {
		config, env [2]string
		lfsconfig   map[string][]string
		want        bool
	}{
		"as git lfs install writes it":   {want: true},
		"a smudge that is not git-lfs":   {config: [2]string{"filter.lfs.smudge", "cat"}},
		"the smudge skipped by config":   {config: [2]string{"filter.lfs.smudge", "git-lfs smudge --skip -- %f"}},
		"GIT_LFS_SKIP_SMUDGE":            {env: [2]string{"GIT_LFS_SKIP_SMUDGE", "1"}},
		"a fetch exclusion":              {config: [2]string{"lfs.fetchexclude", "assets/**"}},
		"a fetch inclusion":              {config: [2]string{"lfs.fetchinclude", "assets/**"}},
		"a relocated store":              {config: [2]string{"lfs.storage", "/elsewhere"}},
		"a .lfsconfig excluding a glob":  {lfsconfig: map[string][]string{"lfs.fetchexclude": {"assets/**"}}},
		"a .lfsconfig excluding a path":  {lfsconfig: map[string][]string{"lfs.fetchexclude": {"assets/a1.bin"}}, want: true},
		"process wins over smudge":       {config: [2]string{"filter.lfs.process", "my-lfs filter-process"}},
		"git lfs install's process form": {config: [2]string{"filter.lfs.process", "git-lfs filter-process"}, want: true},
		"no git-lfs to run it":           {env: [2]string{"PATH", "/usr/bin:/bin"}},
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
			cfg, err := readConfig(ctx, f.dir)
			if err != nil {
				t.Fatal(err)
			}
			r := cfg.rendering("", c.lfsconfig)
			if r.lfs != c.want || r.lfs != (r.why == "") {
				t.Fatalf("lfs %v (why %q), want %v and a reason exactly when the store is out", r.lfs, r.why, c.want)
			}
		})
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
	if f.cloned() {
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

// An existing empty destination's own inheritable ACL reaches what Git
// writes in it, so creation into it does not clone either.
func TestAnEmptyDestinationsACLIsNotCloned(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	for _, name := range []string{"acl-dest-plain", "acl-dest"} {
		dest := filepath.Join(f.r.root, name)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		f.mustRun("chmod", "+a", "group:everyone allow read,file_inherit,directory_inherit", dest)
	}
	f.traced()
	plain, cloned := f.plainAndCloned("acl-dest", "main")
	if f.cloned() {
		t.Fatalf("cloned under the destination's ACL:\n%s", f.log.String())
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

// reconcile removes what the target lacks inside a directory cloned whole,
// or wants as a symlink, and gives directories Git's mode.
func TestReconcileRemovesWhatTheTargetLacks(t *testing.T) {
	dest := t.TempDir()
	write(t, filepath.Join(dest, "d", "keep.txt"), "k", 0o644)
	write(t, filepath.Join(dest, "d", "stray.txt"), "s", 0o644)
	write(t, filepath.Join(dest, "d", "sub", "stray"), "s", 0o644)
	write(t, filepath.Join(dest, "d", "wasdir", "x"), "s", 0o644)
	write(t, filepath.Join(dest, "d", "link"), "a file where a symlink goes", 0o644)
	if err := os.Chmod(filepath.Join(dest, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := &tree{
		blobs: map[string]blob{"d/keep.txt": {mode: "100644"}, "d/wasdir": {mode: "100644"}, "d/link": {mode: "120000"}},
		trees: map[string]string{"d": "x"},
		links: map[string]bool{},
	}
	files, err := reconcile(dest, dst, plan{dirs: []string{"d"}}, 0o022)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{"d/keep.txt"}) {
		t.Fatalf("candidates %v", files)
	}
	for _, gone := range []string{"d/stray.txt", "d/sub", "d/wasdir", "d/link"} {
		if _, err := os.Lstat(filepath.Join(dest, gone)); err == nil {
			t.Errorf("%s survived", gone)
		}
	}
	if info, _ := os.Stat(filepath.Join(dest, "d")); info.Mode().Perm() != 0o755 {
		t.Errorf("directory mode %v", info.Mode().Perm())
	}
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
	if strings.Contains(f.log.String(), "worktree add") {
		t.Fatalf("cloned a %d-entry checkout:\n%s", f.r.indexEntries(), f.log.String())
	}
	if n := f.r.indexEntries(); n != 44 {
		t.Fatalf("index entries %d, want 44", n)
	}
}

// Undoing a failed creation removes that worktree and its registration alone,
// even where Git's removal cannot (an immutable file), and leaves an
// unrelated registration whose checkout is missing for Git's prune to judge.
func TestUnregisterRemovesOnlyItsWorktree(t *testing.T) {
	f := setup(t)
	other := f.create(CreateOptions{Branch: "elsewhere", Base: "main"})
	if err := os.Rename(other.Path, other.Path+".aside"); err != nil {
		t.Fatal(err)
	}
	x := f.create(CreateOptions{Branch: "failed", Base: "main"})
	stuck := filepath.Join(x.Path, "stuck")
	write(t, stuck, "x", 0o644)
	if err := unix.Chflags(stuck, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Chflags(stuck, 0) })
	destGit := f.mustGit(x.Path, "rev-parse", "--absolute-git-dir")
	if err := f.r.unregister(context.Background(), x.Path, destGit); err != nil {
		t.Fatal(err)
	}
	list := f.mustGit(f.dir, "worktree", "list", "--porcelain")
	if f.exists(x.Path) || strings.Contains(list, x.Path) {
		t.Fatal("left the failed worktree behind")
	}
	if !strings.Contains(list, other.Path) {
		t.Fatal("pruned an unrelated registration")
	}
}

// A blob larger than any pointer under an LFS rule is content committed
// before the rule: it is left to Git and never read into memory.
func TestLFSPointersSkipsLargeBlobs(t *testing.T) {
	dst := &tree{blobs: map[string]blob{"a.bin": {id: strings.Repeat("ab", 20), size: maxPointer + 1}}}
	got, err := lfsPointers(context.Background(), filepath.Join(t.TempDir(), "missing"), dst, []string{"a.bin"})
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

// A local branch is checked out by its own commit, even where a tag of the
// same name points elsewhere: the attributes come from the branch.
func TestClonedWorktreeChecksOutTheBranchNotATag(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	write(t, filepath.Join(f.dir, ".gitattributes"), "deep/** text eol=crlf\n", 0o644)
	f.commitAll("CRLF")
	f.rerender()
	f.mustGit(f.dir, "branch", "v1")
	f.mustGit(f.dir, "branch", "v1-plain")
	write(t, filepath.Join(f.dir, ".gitattributes"), "deep/** text eol=lf\n", 0o644)
	f.commitAll("LF")
	f.rerender()
	f.mustGit(f.dir, "tag", "v1")
	f.mustGit(f.dir, "tag", "v1-plain")
	f.cloning(false)
	plain := f.create(CreateOptions{Branch: "v1-plain"}).Path
	f.cloning(true)
	f.traced()
	cloned := f.create(CreateOptions{Branch: "v1"}).Path
	sameShape(t, plain, cloned)
	if !f.cloned() {
		t.Fatalf("did not clone:\n%s", f.log.String())
	}
}

// Checking out a remote branch writes its tracking configuration as it
// registers the worktree; that is no reason to give up cloning.
func TestClonedWorktreeTracksARemoteBranch(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	remoteFixture(t, f)
	for _, name := range []string{"from-remote", "from-remote-plain"} {
		f.mustGit(f.dir, "push", "-q", "origin", "main:refs/heads/"+name)
	}
	f.mustGit(f.dir, "fetch", "-q", "origin")
	f.traced()
	f.cloning(false)
	plain := f.create(CreateOptions{Branch: "from-remote-plain", NoFetch: true}).Path
	f.cloning(true)
	cloned := f.create(CreateOptions{Branch: "from-remote", NoFetch: true}).Path
	sameShape(t, plain, cloned)
	f.shares(plain, cloned, "deep/d0/big.bin")
	if strings.Contains(f.log.String(), "warning") {
		t.Fatalf("warned:\n%s", f.log.String())
	}
}

// cancelOn cancels when the trace reaches a step.
type cancelOn struct {
	step   string
	cancel func()
}

func (c cancelOn) Write(b []byte) (int, error) {
	if strings.Contains(string(b), c.step) {
		c.cancel()
	}
	return len(b), nil
}

// Interrupted once Git's checkout is done, creation leaves the complete
// worktree unlocked, as `git worktree add` does once it reaches its hook.
func TestInterruptedAfterTheCheckoutLeavesItUnlocked(t *testing.T) {
	needClones(t)
	f := setup(t)
	f.fileTree()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cloneTrace = cancelOn{step: "reset --hard", cancel: cancel}
	t.Cleanup(func() { cloneTrace = nil })
	f.r.Create(ctx, CreateOptions{Branch: "interrupted", Base: "main", NonInteractive: true})
	dest := filepath.Join(f.r.root, "interrupted")
	list := f.mustGit(f.dir, "worktree", "list", "--porcelain")
	if !f.exists(dest) || !strings.Contains(list, dest) {
		t.Fatal("removed a complete checkout")
	}
	if strings.Contains(list, "\nlocked") {
		t.Fatalf("left it locked:\n%s", list)
	}
}
