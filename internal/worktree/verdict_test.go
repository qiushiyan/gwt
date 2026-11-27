package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMergedJudgesBranchesWithoutCheckout(t *testing.T) {
	f := setup(t)
	f.mustGit(f.dir, "branch", "at-trunk")
	head := f.mustGit(f.dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.dir, "ahead"), "x", 0644)
	f.mustGit(f.dir, "add", "ahead")
	ahead := f.mustGit(f.dir, "write-tree")
	f.mustGit(f.dir, "reset", "-q")
	os.Remove(filepath.Join(f.dir, "ahead"))
	commit := f.mustGit(f.dir, "commit-tree", ahead, "-p", head, "-m", "ahead")
	f.mustGit(f.dir, "branch", "ahead", commit)
	v, err := f.r.Merged(context.Background(), []string{"at-trunk", "ahead", "missing"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	b := v.Branches
	if len(b) != 3 || !isTrue(b[0].Merged) || b[1].Merged == nil || *b[1].Merged || b[2].Merged != nil || b[2].Error == "" {
		t.Fatalf("%+v", b)
	}
}

func TestTrunkIsRemoteDefaultBranch(t *testing.T) {
	f := setup(t)
	remoteFixture(t, f)
	// A local branch named like the remote ref must not shadow it.
	f.mustGit(f.dir, "branch", "origin/develop")
	tr, err := f.r.Trunk(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := f.mustGit(f.dir, "rev-parse", "refs/remotes/origin/develop")
	if tr.Name != "origin/develop" || tr.Remote != "origin" || tr.Commit != want || !tr.Stale {
		t.Fatalf("%+v", tr)
	}
}

// A PR squash-merged on the remote after our last fetch: list without --fetch
// grades against the cached trunk; refresh and remove fetch it first.
func TestStaleTrunkIsRefreshed(t *testing.T) {
	f := setup(t)
	origin, upstream := remoteFixture(t, f)
	x := f.create(CreateOptions{Branch: "feature", Base: "origin/develop", NoFetch: true})
	write(t, filepath.Join(x.Path, "feature"), "shipped\n", 0644)
	f.mustGit(x.Path, "add", "feature")
	f.mustGit(x.Path, "commit", "-qm", "feature")
	write(t, filepath.Join(upstream, "feature"), "shipped\n", 0644)
	f.mustGit(upstream, "add", "feature")
	f.mustGit(upstream, "commit", "-qm", "Feature (#1)")
	f.mustGit(upstream, "push", "-q", "origin", "develop")

	l, err := f.r.List(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if w := byBranch(t, l)["feature"]; w.Merged == nil || *w.Merged || !l.Trunk.Stale {
		t.Fatalf("cached trunk: %+v %+v", l.Trunk, w)
	}

	// An unreachable remote warns, keeps cached refs, and removal refuses.
	f.mustGit(f.dir, "remote", "set-url", "origin", filepath.Join(f.home, "nowhere.git"))
	result, err := remove1(f.r, "feature", RemoveOptions{})
	if err == nil || result.WorktreeRemoved || !strings.Contains(err.Error(), "origin/develop") {
		t.Fatalf("%+v %v", result, err)
	}
	if !strings.Contains(f.log.String(), "could not refresh origin") {
		t.Fatalf("no fetch warning: %s", f.log.String())
	}

	f.mustGit(f.dir, "remote", "set-url", "origin", origin)
	l, err = f.r.List(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if w := byBranch(t, l)["feature"]; !isTrue(w.Merged) || !l.Trunk.Fetched || l.Trunk.Stale {
		t.Fatalf("refreshed trunk: %+v %+v", l.Trunk, w)
	}
	result, err = remove1(f.r, "feature", RemoveOptions{})
	if err != nil || !result.OK {
		t.Fatalf("%+v %v", result, err)
	}
}

// A fetch within fetch.max_age says nothing about a merge that landed after
// it, and a closeout removes a branch seconds after its PR merges: removal
// fetches once more before an unmerged verdict stands. Work the trunk does not
// hold is still refused, against the trunk that fetch brought.
func TestRemoveFetchesBeforeRefusingUnmerged(t *testing.T) {
	f := setup(t)
	_, upstream := remoteFixture(t, f)
	for _, branch := range []string{"shipped", "open"} {
		x := f.create(CreateOptions{Branch: branch, Base: "origin/develop", NoFetch: true})
		write(t, filepath.Join(x.Path, branch), branch+"\n", 0644)
		f.mustGit(x.Path, "add", branch)
		f.mustGit(x.Path, "commit", "-qm", branch)
	}
	f.mustGit(f.dir, "fetch", "-q", "origin")
	write(t, filepath.Join(upstream, "shipped"), "shipped\n", 0644)
	f.mustGit(upstream, "add", "shipped")
	f.mustGit(upstream, "commit", "-qm", "Shipped (#2)")
	f.mustGit(upstream, "push", "-q", "origin", "develop")
	merge := f.mustGit(upstream, "rev-parse", "HEAD")

	l, err := f.r.List(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if w := byBranch(t, l)["shipped"]; w.Merged == nil || *w.Merged || l.Trunk.Stale {
		t.Fatalf("want a fresh-looking trunk from before the merge: %+v %+v", l.Trunk, w)
	}

	result, err := remove1(f.r, "shipped", RemoveOptions{})
	if err != nil || !result.WorktreeRemoved || !result.BranchDeleted {
		t.Fatalf("%+v %v", result, err)
	}
	result, err = remove1(f.r, "open", RemoveOptions{})
	if err == nil || result.WorktreeRemoved || !strings.Contains(err.Error(), "origin/develop ("+merge[:12]+")") {
		t.Fatalf("%+v %v", result, err)
	}
}

// A branch whose commits cancel out has no patch to match; an empty net diff
// must not read as "already applied".
func TestNoNetChangeIsNotMerged(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "noop"})
	write(t, filepath.Join(x.Path, "x"), "x", 0644)
	f.mustGit(x.Path, "add", "x")
	f.mustGit(x.Path, "commit", "-qm", "add")
	f.mustGit(x.Path, "rm", "-q", "x")
	f.mustGit(x.Path, "commit", "-qm", "remove")
	v, err := f.r.Merged(context.Background(), []string{"noop"}, false, "")
	if err != nil || v.Branches[0].Merged == nil || *v.Branches[0].Merged {
		t.Fatalf("%+v %v", v, err)
	}
}

// The memo is really read (a poisoned entry is served), and its key includes
// the trunk commit, so a moved trunk retires the entry instead of reusing it.
func TestVerdictMemoKeysOnBothCommits(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "open"})
	f.mustGit(x.Path, "commit", "--allow-empty", "-qm", "open work")
	tip := f.mustGit(x.Path, "rev-parse", "HEAD")
	trunk := f.mustGit(f.dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.r.common, "gwt-merged-v1"), tip+" "+trunk+" 1\n", 0644)
	v, err := f.r.Merged(context.Background(), []string{"open"}, false, "")
	if err != nil || !isTrue(v.Branches[0].Merged) {
		t.Fatalf("memo not read: %+v %v", v, err)
	}
	f.mustGit(f.dir, "commit", "--allow-empty", "-qm", "trunk moves on")
	v, err = f.r.Merged(context.Background(), []string{"open"}, false, "")
	if err != nil || v.Branches[0].Merged == nil || *v.Branches[0].Merged {
		t.Fatalf("stale memo reused: %+v %v", v, err)
	}
}

// A fetch killed mid-flight truncates FETCH_HEAD with a fresh mtime; that is
// the least trustworthy state and must read as stale.
func TestFetchFreshness(t *testing.T) {
	f := setup(t)
	remoteFixture(t, f)
	head := filepath.Join(f.r.common, "FETCH_HEAD")
	for _, c := range []struct {
		content string
		age     time.Duration
		stale   bool
	}{{"", 0, true}, {"fetched\n", 0, false}, {"fetched\n", 2 * f.r.config.Fetch.MaxAge, true}} {
		write(t, head, c.content, 0644)
		when := time.Now().Add(-c.age)
		if err := os.Chtimes(head, when, when); err != nil {
			t.Fatal(err)
		}
		tr, err := f.r.Trunk(context.Background(), false)
		if err != nil || tr.Stale != c.stale {
			t.Fatalf("%q aged %v: %+v %v", c.content, c.age, tr, err)
		}
	}
}

// Freshness is repository-wide: a refresh from a linked checkout must count
// for the next call, from that checkout or any other, instead of fetching again.
func TestRefreshFromLinkedCheckoutCounts(t *testing.T) {
	f := setup(t)
	remoteFixture(t, f)
	x := f.create(CreateOptions{Branch: "linked", Base: "origin/develop", NoFetch: true})
	r, err := Open(context.Background(), x.Path, f.home, &f.log)
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.Trunk(context.Background(), true)
	if err != nil || !first.Fetched {
		t.Fatalf("first refresh: %+v %v", first, err)
	}
	for _, from := range []*Repo{r, f.r} {
		again, err := from.Trunk(context.Background(), true)
		if err != nil || again.Fetched || again.Stale {
			t.Fatalf("refetched from %s: %+v %v", from.dir, again, err)
		}
	}
}

// A detached checkout's HEAD is judged by commit id, and --into measures it
// against the caller's own revision instead of the trunk.
func TestMergedCommitIntoRevision(t *testing.T) {
	f := setup(t)
	detached := filepath.Join(f.home, "detached")
	f.mustGit(f.dir, "worktree", "add", "--detach", "-q", detached)
	write(t, filepath.Join(detached, "work"), "shipped\n", 0644)
	f.mustGit(detached, "add", "work")
	f.mustGit(detached, "commit", "-qm", "detached work")
	head := f.mustGit(detached, "rev-parse", "HEAD")
	// "release" squash-lands the same change; the trunk (main) never gets it.
	f.mustGit(f.dir, "switch", "-qc", "release")
	write(t, filepath.Join(f.dir, "work"), "shipped\n", 0644)
	f.mustGit(f.dir, "add", "work")
	f.mustGit(f.dir, "commit", "-qm", "Squash detached work")
	f.mustGit(f.dir, "switch", "-q", "main")
	missing := strings.Repeat("0", 40)
	into, err := f.r.Merged(context.Background(), []string{head, missing}, false, "release")
	if err != nil || into.Trunk.Name != "release" || !isTrue(into.Branches[0].Merged) || into.Branches[1].Merged != nil ||
		!strings.Contains(into.Branches[1].Error, "no local branch or commit") {
		t.Fatalf("--into release: %+v %v", into, err)
	}
	trunk, err := f.r.Merged(context.Background(), []string{head}, false, "")
	if err != nil || trunk.Trunk.Name != "main" || trunk.Branches[0].Merged == nil || *trunk.Branches[0].Merged {
		t.Fatalf("against the trunk: %+v %v", trunk, err)
	}
	if _, err := f.r.Merged(context.Background(), []string{head}, false, "no-such-ref"); err == nil {
		t.Fatal("an unresolvable --into revision passed")
	}
}

func TestRemoveRecognizesMergeStyles(t *testing.T) {
	for _, style := range []string{"merge", "squash", "rebase", "unmerged"} {
		t.Run(style, func(t *testing.T) {
			f := setup(t)
			x := f.create(CreateOptions{Branch: "feature"})
			write(t, filepath.Join(x.Path, "feature"), "one\n", 0644)
			f.mustGit(x.Path, "add", "feature")
			f.mustGit(x.Path, "commit", "-qm", "one")
			first := f.mustGit(x.Path, "rev-parse", "HEAD")
			write(t, filepath.Join(x.Path, "feature"), "one\ntwo\n", 0644)
			f.mustGit(x.Path, "commit", "-qam", "two")
			second := f.mustGit(x.Path, "rev-parse", "HEAD")
			write(t, filepath.Join(f.dir, "unrelated"), "main advanced", 0644)
			f.mustGit(f.dir, "add", "unrelated")
			f.mustGit(f.dir, "commit", "-qm", "advance main")
			switch style {
			case "merge":
				f.mustGit(f.dir, "merge", "--no-ff", "-qm", "merge feature", "feature")
			case "squash":
				f.mustGit(f.dir, "merge", "--squash", "feature")
				f.mustGit(f.dir, "commit", "-qm", "squash feature")
			case "rebase":
				f.mustGit(f.dir, "cherry-pick", first, second)
			}
			result, err := remove1(f.r, "feature", RemoveOptions{})
			if style == "unmerged" {
				if err == nil || result.WorktreeRemoved || result.BranchDeleted {
					t.Fatalf("unmerged content removed: %+v %v", result, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%+v %v", result, err)
			}
		})
	}
}

// The verdict is measured against the trunk, whichever checkout calls remove.
func TestRemoveVerdictIgnoresCaller(t *testing.T) {
	f := setup(t)
	caller := f.create(CreateOptions{Branch: "older-topic"})
	target := f.create(CreateOptions{Branch: "merged"})
	f.mustGit(target.Path, "commit", "--allow-empty", "-qm", "merged commit")
	f.mustGit(f.dir, "merge", "--ff-only", "merged")
	r, err := Open(context.Background(), caller.Path, f.home, &f.log)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := remove1(r, "merged", RemoveOptions{}); err != nil {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestRemovePreservesChangesIntroducedByMergeCommit(t *testing.T) {
	f := setup(t)
	feature := f.create(CreateOptions{Branch: "feature"})
	side := f.create(CreateOptions{Branch: "side"})
	write(t, filepath.Join(feature.Path, "feature"), "feature", 0644)
	f.mustGit(feature.Path, "add", "feature")
	f.mustGit(feature.Path, "commit", "-qm", "feature change")
	featureTip := f.mustGit(feature.Path, "rev-parse", "HEAD")
	write(t, filepath.Join(side.Path, "side"), "side", 0644)
	f.mustGit(side.Path, "add", "side")
	f.mustGit(side.Path, "commit", "-qm", "side change")
	sideTip := f.mustGit(side.Path, "rev-parse", "HEAD")
	f.mustGit(feature.Path, "merge", "--no-ff", "--no-commit", "side")
	write(t, filepath.Join(feature.Path, "merge-only"), "keep this merge edit", 0644)
	f.mustGit(feature.Path, "add", "merge-only")
	f.mustGit(feature.Path, "commit", "-qm", "merge with additional edits")
	// All non-merge commits are replayed; the merge commit's own edit is not.
	f.mustGit(f.dir, "cherry-pick", featureTip, sideTip)
	result, err := remove1(f.r, "feature", RemoveOptions{})
	if err == nil || result.WorktreeRemoved || result.BranchDeleted {
		t.Fatalf("merge-only work discarded: %+v %v", result, err)
	}
}

func TestRemovePreservesWhitespaceChangeAfterSquash(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "feature"})
	write(t, filepath.Join(x.Path, "script.py"), "if True:\n    print('one')\n    print('two')\n", 0644)
	f.mustGit(x.Path, "add", "script.py")
	f.mustGit(x.Path, "commit", "-qm", "feature")
	f.mustGit(f.dir, "merge", "--squash", "feature")
	f.mustGit(f.dir, "commit", "-qm", "squash feature")
	write(t, filepath.Join(x.Path, "script.py"), "if True:\n    print('one')\nprint('two')\n", 0644)
	f.mustGit(x.Path, "commit", "-qam", "change indentation")
	result, err := remove1(f.r, "feature", RemoveOptions{})
	if err == nil || result.WorktreeRemoved || result.BranchDeleted {
		t.Fatalf("unmerged indentation discarded: %+v %v", result, err)
	}
}
