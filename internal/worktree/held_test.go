package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// occupy runs a process in dir until the returned function stops it.
func occupy(t *testing.T, dir string) (stop func()) {
	t.Helper()
	// cat blocks on the pipe, so nothing here waits on a clock.
	cmd := exec.Command("cat")
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = func() { in.Close(); cmd.Wait() }
	t.Cleanup(stop)
	return stop
}

func startsIn(dir string) error {
	cmd := exec.Command("true")
	cmd.Dir = dir
	return cmd.Run()
}

// A session still in a removed checkout keeps a directory to start its hooks
// from, until it exits and a later removal clears the path and its parents.
func TestRemoveLeavesAHeldCheckoutsPathUsable(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "topic/held"})
	below := filepath.Join(x.Path, "application")
	if err := os.Mkdir(below, 0755); err != nil {
		t.Fatal(err)
	}
	stop := occupy(t, below)
	result, err := remove1(f.r, "topic/held", RemoveOptions{})
	if err != nil || !result.WorktreeRemoved || !result.BranchDeleted {
		t.Fatalf("%+v %v", result, err)
	}
	if err := startsIn(x.Path); err != nil {
		t.Fatalf("a process cannot start in the held path: %v", err)
	}
	if entries, _ := os.ReadDir(x.Path); len(entries) != 0 {
		t.Fatalf("held path is not empty: %v", entries)
	}
	if strings.Contains(f.mustGit(f.dir, "worktree", "list", "--porcelain"), "topic/held") {
		t.Fatal("registration remains")
	}
	if !strings.Contains(f.log.String(), "still run there") {
		t.Fatalf("the caller was not told: %q", f.log.String())
	}

	// Another removal leaves it alone while the process runs.
	f.create(CreateOptions{Branch: "other"})
	if _, err := remove1(f.r, "other", RemoveOptions{}); err != nil || !f.exists(x.Path) {
		t.Fatalf("held path cleared under its process: %v", err)
	}
	stop()
	f.create(CreateOptions{Branch: "another"})
	if _, err := remove1(f.r, "another", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.exists(filepath.Dir(x.Path)) {
		t.Fatal("held path or its parent remains after its process exited")
	}
	if entries, _ := os.ReadDir(f.r.heldDir()); len(entries) != 0 {
		t.Fatalf("records remain: %v", entries)
	}
}

func TestRemoveLeavesNothingForAnUnheldCheckout(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "idle"})
	// A sibling whose name extends this one's is not inside it.
	sibling := f.create(CreateOptions{Branch: "idle-2"})
	occupy(t, sibling.Path)
	if _, err := remove1(f.r, "idle", RemoveOptions{}); err != nil || f.exists(x.Path) || f.exists(f.r.heldDir()) {
		t.Fatalf("path or record left: %v", err)
	}
}

// A held path is a free slot. The checkout that takes it is never cleared,
// and when it goes too, the first session still has its directory.
func TestAHeldPathCanBeCreatedAgain(t *testing.T) {
	f := setup(t)
	x := f.create(CreateOptions{Branch: "again"})
	stop := occupy(t, x.Path)
	if _, err := remove1(f.r, "again", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	f.create(CreateOptions{Branch: "again"})
	second := occupy(t, x.Path)
	if _, err := remove1(f.r, "again", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	second()
	f.r.releaseHeld()
	if err := startsIn(x.Path); err != nil {
		t.Fatalf("the first session lost its directory: %v", err)
	}
	f.create(CreateOptions{Branch: "again"})
	write(t, filepath.Join(x.Path, "work"), "x", 0644)
	stop()
	f.r.releaseHeld()
	if !f.exists(filepath.Join(x.Path, "work")) || !f.exists(filepath.Join(x.Path, ".git")) {
		t.Fatal("clearing a held path touched the checkout that replaced it")
	}
}
