package worktree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRemoveCheckoutAndBranch(t *testing.T) {
	f := setup(t)
	write(t, filepath.Join(f.dir, ".gitignore"), ".env\n", 0644)
	f.mustGit(f.dir, "add", ".gitignore")
	f.mustGit(f.dir, "commit", "-qm", "ignore env")
	write(t, filepath.Join(f.dir, ".env"), "prerequisite", 0600)
	x := f.create(CreateOptions{Branch: "done/nested"})
	l, err := f.r.List(context.Background(), false)
	if err != nil || !byBranch(t, l)["done/nested"].Removable || byBranch(t, l)["main"].Removable {
		t.Fatalf("removable: %+v %v", l.Worktrees, err)
	}
	result, err := remove1(f.r, "done/nested", RemoveOptions{})
	if err != nil || !result.WorktreeRemoved || !result.BranchDeleted || result.RecoveryRef != "" {
		t.Fatalf("%+v %v", result, err)
	}
	if f.exists(x.Path) || f.hasRef("refs/heads/done/nested") || strings.Contains(f.mustGit(f.dir, "worktree", "list"), x.Path) {
		t.Fatal("checkout, branch or registration remains")
	}
	if f.exists(filepath.Dir(x.Path)) {
		t.Fatal("empty parent remains")
	}
	if _, err := remove1(f.r, "done/nested", RemoveOptions{}); err == nil {
		t.Fatal("missing tree reported success")
	}
}

// --force deletes unmerged work only with its tip kept as a recovery ref.
func TestRemoveUnmergedRequiresForce(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "unmerged"})
	f.mustGit(x.Path, "commit", "--allow-empty", "-qm", "unmerged work")
	tip := f.mustGit(x.Path, "rev-parse", "HEAD")
	result, err := remove1(f.r, "unmerged", RemoveOptions{})
	if err == nil || result.WorktreeRemoved || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("%+v %v", result, err)
	}
	if !f.exists(x.Path) {
		t.Fatal("preflight removed checkout")
	}
	result, err = remove1(f.r, "unmerged", RemoveOptions{Force: true})
	if err != nil || !result.BranchDeleted || result.RecoveryRef == "" {
		t.Fatalf("%+v %v", result, err)
	}
	if got := f.mustGit(f.dir, "rev-parse", result.RecoveryRef); got != tip {
		t.Fatalf("recovery ref %s is %s, want the tip %s", result.RecoveryRef, got, tip)
	}
}

func TestRemoveBranchWithoutCheckout(t *testing.T) {
	f := setup(t)
	f.mustGit(f.dir, "branch", "landed")
	f.mustGit(f.dir, "branch", "ahead")
	f.mustGit(f.dir, "update-ref", "refs/heads/ahead", f.mustGit(f.dir, "commit-tree", "-p", "HEAD", "-m", "ahead", f.mustGit(f.dir, "rev-parse", "HEAD^{tree}")))
	tip := f.mustGit(f.dir, "rev-parse", "ahead")
	if _, err := remove1(f.r, "landed", RemoveOptions{KeepBranch: true}); err == nil || !strings.Contains(err.Error(), "nothing to remove") {
		t.Fatal(err)
	}
	result, err := remove1(f.r, "landed", RemoveOptions{})
	if err != nil || result.WorktreeRemoved || !result.BranchDeleted || result.RecoveryRef != "" || f.hasRef("refs/heads/landed") {
		t.Fatalf("merged branch: %+v %v", result, err)
	}
	if _, err := remove1(f.r, "ahead", RemoveOptions{}); err == nil || !f.hasRef("refs/heads/ahead") {
		t.Fatalf("unmerged branch deleted: %v", err)
	}
	result, err = remove1(f.r, "ahead", RemoveOptions{Force: true})
	if err != nil || f.hasRef("refs/heads/ahead") || f.mustGit(f.dir, "rev-parse", result.RecoveryRef) != tip {
		t.Fatalf("forced branch: %+v %v", result, err)
	}
}

func TestRemoveKeepBranch(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "kept"})
	f.mustGit(x.Path, "commit", "--allow-empty", "-qm", "unmerged work")
	result, err := remove1(f.r, x.Path, RemoveOptions{KeepBranch: true})
	if err != nil || !result.WorktreeRemoved || result.BranchDeleted || result.Branch != "kept" || result.RecoveryRef != "" {
		t.Fatalf("%+v %v", result, err)
	}
	if f.exists(x.Path) || !f.hasRef("refs/heads/kept") {
		t.Fatal("checkout remains or branch gone")
	}
}

// A detached checkout's commits may be referenced nowhere else.
func TestRemoveDetachedCheckoutKeepsHead(t *testing.T) {
	f := setup(t)
	path := filepath.Join(f.home, "detached")
	f.mustGit(f.dir, "worktree", "add", "-q", "--detach", path)
	f.mustGit(path, "commit", "--allow-empty", "-qm", "detached work")
	head := f.mustGit(path, "rev-parse", "HEAD")
	result, err := remove1(f.r, path, RemoveOptions{})
	if err != nil || !result.WorktreeRemoved || f.exists(path) || f.mustGit(f.dir, "rev-parse", result.RecoveryRef) != head {
		t.Fatalf("%+v %v", result, err)
	}
	if _, err := remove1(f.r, filepath.Join(f.home, "never-registered"), RemoveOptions{}); err == nil {
		t.Fatal("unregistered path removed")
	}
}

// brief offers --force when the local tip equals a merged PR's head; the tip
// can move before an agent runs the command.
func TestRemoveExpectHead(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "pr"})
	f.mustGit(x.Path, "commit", "--allow-empty", "-qm", "reviewed")
	reviewed := f.mustGit(x.Path, "rev-parse", "HEAD")
	f.mustGit(x.Path, "commit", "--allow-empty", "-qm", "after review")
	if _, err := remove1(f.r, "pr", RemoveOptions{Force: true, ExpectHead: reviewed}); err == nil || !f.exists(x.Path) || !f.hasRef("refs/heads/pr") {
		t.Fatalf("moved tip removed: %v", err)
	}
	if _, err := remove1(f.r, "pr", RemoveOptions{Force: true, ExpectHead: f.mustGit(x.Path, "rev-parse", "HEAD")}); err != nil {
		t.Fatal(err)
	}
}

// Every refusal here is also list's: removable false.
func TestRemoveProtectsWorktrees(t *testing.T) {
	for kind, reason := range map[string]string{
		"main": "main worktree", "current": "current worktree", "locked": "locked",
		"dirty": "changes", "untracked": "changes", "assume-unchanged": "changes",
		"skip-worktree": "changes", "nesting": "contains another worktree",
	} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			x := f.create(CreateOptions{Branch: "protected"})
			branch := "protected"
			write(t, filepath.Join(x.Path, "tracked"), "before", 0644)
			f.mustGit(x.Path, "add", "tracked")
			f.mustGit(x.Path, "commit", "-qm", "track file")
			f.mustGit(f.dir, "merge", "-q", "--ff-only", "protected")
			switch kind {
			case "main":
				branch = "main"
			case "current":
				subdir := filepath.Join(x.Path, "subdir")
				if err := os.Mkdir(subdir, 0755); err != nil {
					t.Fatal(err)
				}
				r, err := Open(context.Background(), subdir, f.home, &f.log)
				if err != nil {
					t.Fatal(err)
				}
				f.r = r
			case "dirty":
				write(t, filepath.Join(x.Path, "tracked"), "after", 0644)
			case "untracked":
				write(t, filepath.Join(x.Path, "precious"), "keep", 0644)
			case "assume-unchanged", "skip-worktree":
				f.mustGit(x.Path, "update-index", "--"+kind, "tracked")
				write(t, filepath.Join(x.Path, "tracked"), "hidden edit", 0644)
				if f.mustGit(x.Path, "status", "--porcelain") != "" {
					t.Fatal("status sees the edit; the case tests nothing")
				}
			case "locked":
				f.mustGit(f.dir, "worktree", "lock", x.Path)
			case "nesting":
				// Ignored, so only the nesting can refuse it.
				write(t, filepath.Join(f.r.common, "info", "exclude"), "inner/\n", 0644)
				f.mustGit(f.dir, "worktree", "add", "-q", "-b", "inner", filepath.Join(x.Path, "inner"))
			}
			l, err := f.r.List(context.Background(), false)
			if err != nil || byBranch(t, l)[branch].Removable {
				t.Fatalf("list calls it removable: %+v %v", byBranch(t, l)[branch], err)
			}
			result, err := remove1(f.r, branch, RemoveOptions{Force: true})
			if err == nil || !strings.Contains(err.Error(), reason) || result.WorktreeRemoved || result.BranchDeleted {
				t.Fatalf("%+v %v", result, err)
			}
			if !f.exists(filepath.Join(x.Path, "tracked")) {
				t.Fatal("checkout touched")
			}
		})
	}
}

// A status that cannot be read is unknown state, never clean: list does not
// call it merged or removable, and removal keeps it even with --discard-dirty
// when it cannot be snapshotted.
func TestUnreadableStatusIsNeverClean(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "broken"})
	write(t, filepath.Join(x.Path, "precious"), "only copy", 0644)
	gitfile := filepath.Join(x.Path, ".git")
	if err := os.Chmod(gitfile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(gitfile, 0644) })
	l, err := f.r.List(context.Background(), false)
	if w := byBranch(t, l)["broken"]; err != nil || !w.Dirty || w.Merged != nil || w.Removable || w.Error == "" {
		t.Fatalf("%+v %v", w, err)
	}
	for _, o := range []RemoveOptions{{}, {DiscardDirty: true}} {
		if _, err := remove1(f.r, "broken", o); err == nil || !f.exists(filepath.Join(x.Path, "precious")) {
			t.Fatalf("%+v: removed unknown state: %v", o, err)
		}
	}
}

// --discard-dirty: the snapshot holds tracked edits and untracked files but
// not ignored ones, and is parented on HEAD, which it therefore keeps too.
func TestRemoveDiscardDirtySnapshots(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "snapme"})
	write(t, filepath.Join(x.Path, ".gitignore"), "ignore-me\n", 0644)
	write(t, filepath.Join(x.Path, "tracked.txt"), "base\n", 0644)
	f.mustGit(x.Path, "add", ".")
	f.mustGit(x.Path, "commit", "-qm", "base")
	tip := f.mustGit(x.Path, "rev-parse", "HEAD")
	write(t, filepath.Join(x.Path, "tracked.txt"), "base\ntracked-edit\n", 0644)
	write(t, filepath.Join(x.Path, "untracked.txt"), "brand new\n", 0644)
	write(t, filepath.Join(x.Path, "ignore-me"), "ignored\n", 0644)
	result, err := remove1(f.r, "snapme", RemoveOptions{DiscardDirty: true, KeepBranch: true})
	if err != nil || !result.WorktreeRemoved || result.RecoveryRef == "" || f.exists(x.Path) {
		t.Fatalf("%+v %v", result, err)
	}
	ref := result.RecoveryRef
	if got := f.mustGit(f.dir, "show", ref+":untracked.txt"); got != "brand new" {
		t.Fatalf("untracked file: %q", got)
	}
	if got := f.mustGit(f.dir, "show", ref+":tracked.txt"); !strings.Contains(got, "tracked-edit") {
		t.Fatalf("tracked edit: %q", got)
	}
	if _, err := git(context.Background(), f.dir, "cat-file", "-e", ref+":ignore-me"); err == nil {
		t.Fatal("ignored file in snapshot")
	}
	if got := f.mustGit(f.dir, "rev-parse", ref+"^"); got != tip {
		t.Fatalf("snapshot parent %s, want HEAD %s", got, tip)
	}
}

// A staged version later changed in the working tree is in neither HEAD nor
// the working state; the snapshot's second parent keeps the index.
func TestRemoveDiscardDirtyKeepsTheIndex(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "staged"})
	write(t, filepath.Join(x.Path, "file"), "base\n", 0644)
	f.mustGit(x.Path, "add", "file")
	f.mustGit(x.Path, "commit", "-qm", "base")
	write(t, filepath.Join(x.Path, "file"), "staged only\n", 0644)
	f.mustGit(x.Path, "add", "file")
	write(t, filepath.Join(x.Path, "file"), "base\n", 0644)
	result, err := remove1(f.r, "staged", RemoveOptions{DiscardDirty: true, KeepBranch: true})
	if err != nil || !result.WorktreeRemoved {
		t.Fatalf("%+v %v", result, err)
	}
	if got, err := git(context.Background(), f.dir, "show", result.RecoveryRef+"^2:file"); err != nil || got != "staged only" {
		t.Fatalf("staged content: %q %v", got, err)
	}
}

// The snapshot is built in a scratch index: staging the user's files as a
// side effect would change the state being preserved.
func TestSnapshotLeavesCheckoutIndexAlone(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "index"})
	write(t, filepath.Join(x.Path, "untracked.txt"), "new", 0644)
	if _, err := snapshot(context.Background(), x.Path, "test"); err != nil {
		t.Fatal(err)
	}
	if got := f.mustGit(x.Path, "status", "--porcelain"); got != "?? untracked.txt" {
		t.Fatalf("status after snapshot: %q", got)
	}
	if f.hasRef("refs/stash") {
		t.Fatal("snapshot used the stash")
	}
}

// One batch, distinct refs: feat/x and feat-x flatten alike.
func TestRemoveBatchKeepsRefsApart(t *testing.T) {
	f := setup(t)
	var paths []string
	for _, b := range []string{"feat/x", "feat-x"} {
		x := f.create(CreateOptions{Branch: b})
		write(t, filepath.Join(x.Path, "wip"), b, 0644)
		paths = append(paths, x.Path)
	}
	results := f.r.Remove(context.Background(), paths, RemoveOptions{DiscardDirty: true, KeepBranch: true})
	a, b := results[0].RecoveryRef, results[1].RecoveryRef
	if !results[0].OK || !results[1].OK || a == b || filepath.Dir(a) != filepath.Dir(b) {
		t.Fatalf("%+v", results)
	}
	if f.mustGit(f.dir, "show", a+":wip") != "feat/x" || f.mustGit(f.dir, "show", b+":wip") != "feat-x" {
		t.Fatal("a snapshot overwrote the other")
	}
}

// Recovery refs pin objects forever unless they expire; 0 keeps them. Every
// removal expires them.
func TestRecoveryRefsExpire(t *testing.T) {
	f := setup(t)
	head := f.mustGit(f.dir, "rev-parse", "HEAD")
	old := recoveryNS + "/1700000000.1/001-old"
	recent := fmt.Sprintf("%s/%d.1/001-recent", recoveryNS, time.Now().Unix())
	f.mustGit(f.dir, "update-ref", old, head)
	f.mustGit(f.dir, "update-ref", recent, head)
	f.mustGit(f.dir, "branch", "first")
	if _, err := remove1(f.r, "first", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.hasRef(old) || !f.hasRef(recent) {
		t.Fatal("30-day default: old ref kept or recent ref dropped")
	}
	f.configure(`recovery.keep = "0"`)
	f.mustGit(f.dir, "update-ref", old, head)
	f.mustGit(f.dir, "branch", "second")
	if _, err := remove1(f.r, "second", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if !f.hasRef(old) {
		t.Fatal("keep = 0 expired a ref")
	}
}

// TestHelperRemove is the caller TestRemoveSweepsTrash hangs up; it does
// nothing unless that test runs it.
func TestHelperRemove(t *testing.T) {
	dir := os.Getenv("GWT_TEST_REMOVE_REPO")
	if dir == "" {
		return
	}
	r, err := Open(context.Background(), dir, os.Getenv("HOME"), os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if x := r.Remove(context.Background(), []string{os.Getenv("GWT_TEST_REMOVE_TARGET")}, RemoveOptions{})[0]; !x.OK {
		t.Fatal(x.Error)
	}
}

// The checkout leaves at once; a detached process deletes it with any batch a
// killed run left, and spares a batch another run may still be sweeping. The
// deletion survives the hangup a closing tmux popup sends its caller's process
// group the moment the caller exits.
func TestRemoveSweepsTrash(t *testing.T) {
	f := setup(t)
	trash := filepath.Join(f.home, "dev", ".worktrees", ".trash")
	abandoned, live := filepath.Join(trash, "1.1"), filepath.Join(trash, "2.2")
	for _, d := range []string{abandoned, live} {
		write(t, filepath.Join(d, "1", "file"), "x", 0644)
	}
	hour := time.Now().Add(-time.Hour)
	os.Chtimes(abandoned, hour, hour)
	x := f.create(CreateOptions{Branch: "swept"})
	// A slow rm is still running when the hangup lands.
	bin := t.TempDir()
	write(t, filepath.Join(bin, "rm"), "#!/bin/sh\nsleep 1\nexec /bin/rm \"$@\"\n", 0755)
	caller := exec.Command(os.Args[0], "-test.run=^TestHelperRemove$")
	caller.Env = append(os.Environ(), "GWT_TEST_REMOVE_REPO="+f.dir, "GWT_TEST_REMOVE_TARGET=swept",
		"PATH="+bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	caller.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if out, err := caller.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	syscall.Kill(-caller.Process.Pid, syscall.SIGHUP)
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, _ := os.ReadDir(trash)
		if len(entries) == 1 && entries[0].Name() == "2.2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("trash after sweep: %v (checkout %s)", entries, x.Path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A batch older than the grace can still be under its own run's rm. When a
// second rm deletes the same tree it can stop silently, status 0, leaving the
// operands after it; the stub rm does that on the busy batch. This run's
// checkout must go regardless: on 2026-11-27 37 removals two minutes apart
// left 15 batches, 91 GiB, until an unrelated removal swept them.
func TestRemoveSweepSurvivesACollidingDeletion(t *testing.T) {
	f := setup(t)
	trash := filepath.Join(f.home, "dev", ".worktrees", ".trash")
	busy := filepath.Join(trash, "1.1")
	write(t, filepath.Join(busy, "1", "file"), "x", 0644)
	hour := time.Now().Add(-time.Hour)
	os.Chtimes(busy, hour, hour)
	f.create(CreateOptions{Branch: "collides"})
	bin := t.TempDir()
	write(t, filepath.Join(bin, "rm"), "#!/bin/sh\nfor a do case $a in */.trash/1.1) exit 0;; esac; done\nexec /bin/rm \"$@\"\n", 0755)
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	if _, err := remove1(f.r, "collides", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, _ := os.ReadDir(trash)
		if len(entries) == 1 && entries[0].Name() == "1.1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("trash after sweep: %v, want only the busy batch 1.1", entries)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRemoveUsesRegistrationAfterRootChange(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "old-root"})
	f.configure(`worktree_root = "~/new-root"`)
	result, err := remove1(f.r, "old-root", RemoveOptions{})
	if err != nil || result.Path == filepath.Join(f.r.root, "old-root") {
		t.Fatalf("%+v %v", result, err)
	}
	if f.exists(x.Path) {
		t.Fatal("old checkout remains")
	}
}

// Evidence read before the verdict's fetch is stale by the time removal acts:
// a commit or a new file that lands meanwhile stops the removal.
func TestRemoveRevalidatesAfterTheVerdict(t *testing.T) {
	for change, act := range map[string]string{
		"commit": `git -C "$WT" commit -q --allow-empty -m late`,
		"file":   `echo late > "$WT/late"`,
	} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			remoteFixture(t, f)
			x := f.create(CreateOptions{Branch: "landed", Base: "origin/develop", NoFetch: true})
			tip := f.mustGit(x.Path, "rev-parse", "HEAD")
			// The fetch's upload-pack changes the checkout mid-removal.
			hook := filepath.Join(f.home, "upload-pack")
			ran := filepath.Join(f.home, "changed")
			write(t, hook, "#!/bin/sh\nunset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE\n"+act+" && touch \"$RAN\"\nexec git-upload-pack \"$@\"\n", 0755)
			f.mustGit(f.dir, "config", "remote.origin.uploadpack", hook)
			t.Setenv("WT", x.Path)
			t.Setenv("RAN", ran)
			result, err := remove1(f.r, "landed", RemoveOptions{ExpectHead: tip})
			if !f.exists(ran) {
				t.Fatal("the fetch never changed the checkout; the case tests nothing")
			}
			if err == nil || result.WorktreeRemoved || result.BranchDeleted || !f.exists(x.Path) {
				t.Fatalf("%+v %v", result, err)
			}
		})
	}
}

// A commit that lands on the branch after the recheck survives: the delete
// names the tip that was judged and kept, so a newer tip refuses it.
func TestRemoveKeepsATipThatMovedAfterTheRecheck(t *testing.T) {
	f := setup(t)
	main := f.mustGit(f.dir, "rev-parse", "HEAD")
	tree := f.mustGit(f.dir, "rev-parse", "HEAD^{tree}")
	tip := f.mustGit(f.dir, "commit-tree", tree, "-p", main, "-m", "unmerged")
	f.mustGit(f.dir, "branch", "racing", tip)
	late := f.mustGit(f.dir, "commit-tree", tree, "-p", tip, "-m", "late")
	// Writing the recovery ref is the last ref update before the delete; the
	// hook advances the branch right then.
	ran := filepath.Join(f.home, "advanced")
	write(t, filepath.Join(f.r.common, "hooks", "reference-transaction"), `#!/bin/sh
[ "$1" = committed ] || exit 0
grep -q ' refs/wt-trash/' || exit 0
[ -e "$RAN" ] && exit 0
touch "$RAN"
git update-ref refs/heads/racing "$LATE"
`, 0755)
	t.Setenv("RAN", ran)
	t.Setenv("LATE", late)
	result, err := remove1(f.r, "racing", RemoveOptions{Force: true})
	if !f.exists(ran) {
		t.Fatal("the hook never advanced the branch; the case tests nothing")
	}
	if err == nil || result.BranchDeleted || !strings.Contains(err.Error(), "remains") {
		t.Fatalf("%+v %v", result, err)
	}
	if got := f.mustGit(f.dir, "rev-parse", "refs/heads/racing"); got != late {
		t.Fatalf("branch is %s, want the late commit %s", got, late)
	}
}

// A checkout already in the trash when unregistering it fails is gone, and
// the result says so: the sweep deletes it either way.
func TestRemoveReportsAMovedCheckout(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "moved"})
	admin := filepath.Join(f.r.common, "worktrees")
	if err := os.Chmod(admin, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(admin, 0755) })
	result, err := remove1(f.r, "moved", RemoveOptions{KeepBranch: true})
	if err == nil || !result.WorktreeRemoved || f.exists(x.Path) || !strings.Contains(err.Error(), "git worktree prune") {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestRemoveReportsPartialFailure(t *testing.T) {
	f := setup(t)
	f.create(CreateOptions{Branch: "locked-ref"})
	// Worktree removal can succeed while branch deletion fails on a ref lock.
	write(t, filepath.Join(f.r.common, "refs/heads/locked-ref.lock"), "busy", 0644)
	result, err := remove1(f.r, "locked-ref", RemoveOptions{})
	if err == nil || result.OK || !result.WorktreeRemoved || result.BranchDeleted {
		t.Fatalf("%+v %v", result, err)
	}
	if !strings.Contains(err.Error(), "inspect git branch -v") {
		t.Fatal(err)
	}
}

func TestRemovePrunableRegistration(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "missing"})
	if err := os.RemoveAll(x.Path); err != nil {
		t.Fatal(err)
	}
	result, err := remove1(f.r, "missing", RemoveOptions{})
	if err != nil || !result.WorktreeRemoved || !result.BranchDeleted {
		t.Fatalf("%+v %v", result, err)
	}
	if strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), "refs/heads/missing") {
		t.Fatal("registration remains")
	}
}

// An edit that keeps a file's size and mtime is invisible to a status that
// trusts neither ctime nor the finer stat fields, as core.trustctime=false
// and core.checkStat=minimal configure it. Removal reads dirt with every
// field Git can check, so such an edit still refuses removal, and
// --discard-dirty still keeps it.
func TestRemoveSeesEditsAStatConfigHides(t *testing.T) {
	for name, kv := range map[string][2]string{
		"trustctime off":    {"core.trustctime", "false"},
		"checkStat minimal": {"core.checkStat", "minimal"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			write(t, filepath.Join(f.dir, "notes.txt"), "draft one\n", 0644)
			f.mustGit(f.dir, "add", "notes.txt")
			f.mustGit(f.dir, "commit", "-qm", "notes")
			f.mustGit(f.dir, "config", kv[0], kv[1])
			x := f.create(CreateOptions{Branch: "quiet-edit"})
			p := filepath.Join(x.Path, "notes.txt")
			// The index records the file as it is now, and the edit lands in a
			// later second, so only the content and ctime tell them apart.
			time.Sleep(1100 * time.Millisecond)
			f.mustGit(x.Path, "update-index", "--really-refresh")
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			write(t, p, "draft two\n", 0644)
			if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if out := f.mustGit(x.Path, "status", "--porcelain"); out != "" {
				t.Fatalf("the fixture no longer hides the edit from plain status: %q", out)
			}
			if _, err := remove1(f.r, "quiet-edit", RemoveOptions{KeepBranch: true}); err == nil || !f.exists(x.Path) {
				t.Fatalf("removed a checkout holding an edit: %v", err)
			}
			result, err := remove1(f.r, "quiet-edit", RemoveOptions{KeepBranch: true, DiscardDirty: true})
			if err != nil || result.RecoveryRef == "" {
				t.Fatalf("%+v %v", result, err)
			}
			if got := f.mustGit(f.dir, "show", result.RecoveryRef+":notes.txt"); got != "draft two" {
				t.Fatalf("recovery ref holds %q", got)
			}
		})
	}
}

// Apple's Git compares ctime in whole seconds: an edit in the second Git last
// recorded a file, keeping its size and restoring its mtime, leaves every stat
// field Git compares as it was, under any configuration. Removal still sees
// it, and keeps it in the recovery ref, whatever the file is called: a name
// Git would read as quoted, or one holding a newline.
func TestRemoveSeesAnEditInTheSecondGitRecorded(t *testing.T) {
	for name, file := range map[string]string{
		"plain":   "notes.txt",
		"quoted":  `"notes.txt"`, // beside an unchanged notes.txt
		"newline": "notes\nnext.txt",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			write(t, filepath.Join(f.dir, "notes.txt"), "draft one\n", 0644)
			write(t, filepath.Join(f.dir, file), "draft one\n", 0644)
			f.mustGit(f.dir, "add", "-A")
			f.mustGit(f.dir, "commit", "-qm", "notes")
			x := f.create(CreateOptions{Branch: "same-second"})
			p := filepath.Join(x.Path, file)
			old := time.Now().Add(-time.Hour)
			for attempt := 0; ; attempt++ {
				// Everything below lands in one second; retry if it straddles one.
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
				start := time.Now().Unix()
				write(t, p, "draft one\n", 0644)
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
				f.mustGit(x.Path, "update-index", "--really-refresh")
				write(t, p, "draft two\n", 0644)
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
				if time.Now().Unix() == start {
					break
				}
				if attempt == 3 {
					t.Skip("could not fit the edit into one second")
				}
			}
			if out := f.mustGit(x.Path, "status", "--porcelain"); out != "" {
				t.Fatalf("the fixture no longer hides the edit from plain status: %q", out)
			}
			if _, err := remove1(f.r, "same-second", RemoveOptions{KeepBranch: true}); err == nil || !f.exists(x.Path) {
				t.Fatalf("removed a checkout holding an edit: %v", err)
			}
			result, err := remove1(f.r, "same-second", RemoveOptions{KeepBranch: true, DiscardDirty: true})
			if err != nil || result.RecoveryRef == "" {
				t.Fatalf("%+v %v", result, err)
			}
			if got := f.mustGit(f.dir, "show", result.RecoveryRef+":"+file); got != "draft two" {
				t.Fatalf("recovery ref holds %q", got)
			}
		})
	}
}

// A ctime that moved with the content unchanged, as a chmod and its undo
// leave it, is no edit: removal takes the checkout, whatever the name, and
// for a symlink Git checked out as a file (core.symlinks false).
func TestRemoveTakesACheckoutWhoseOnlyChangeIsItsCtime(t *testing.T) {
	for name, file := range map[string]string{
		"newline": "notes\nnext.txt",
		"symlink": "link",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if name == "symlink" {
				if err := os.Symlink("target.txt", filepath.Join(f.dir, file)); err != nil {
					t.Fatal(err)
				}
				f.mustGit(f.dir, "config", "core.symlinks", "false")
			} else {
				write(t, filepath.Join(f.dir, file), "draft one\n", 0644)
			}
			f.mustGit(f.dir, "add", "-A")
			f.mustGit(f.dir, "commit", "-qm", "notes")
			x := f.create(CreateOptions{Branch: "only-ctime"})
			p := filepath.Join(x.Path, file)
			// Both are regular files on disk, the symlink by core.symlinks.
			if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("the fixture's %s is %v (%v)", file, info, err)
			}
			for _, mode := range []os.FileMode{0600, 0644} {
				if err := os.Chmod(p, mode); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := remove1(f.r, "only-ctime", RemoveOptions{KeepBranch: true}); err != nil || f.exists(x.Path) {
				t.Fatalf("refused a clean checkout: %v", err)
			}
		})
	}
}
