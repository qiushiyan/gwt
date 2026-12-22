package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A process can outlive its checkout: a merged PR's closeout removes the
// worktree another agent session still runs in. That session starts each hook
// and command from the path it began in, and starting a process in a missing
// directory fails before the program runs (ENOENT). So a removal leaves an
// empty directory where a held checkout stood, which create accepts as a free
// slot, and a later removal takes it away once its holders have exited.
//
// Renaming a checkout into the trash takes its holders' working directories
// with it, so nobody can be matched to the old path afterwards. The holders
// are therefore read before the rename and recorded in
// <worktree_root>/.held/<hash of the path>: the path, then one pid a line.

// holders lists the processes working in path or below it. It is best effort:
// without lsof, or an answer in time, the checkout counts as unheld.
func holders(ctx context.Context, path string) []int {
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		lsof = "/usr/sbin/lsof" // macOS keeps it off some callers' PATH
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Exit 1 only says some process could not be read; the rest are listed.
	out, _ := exec.CommandContext(ctx, lsof, "-w", "-a", "-u", strconv.Itoa(os.Getuid()), "-d", "cwd", "-Fpn").Output()
	path = canonical(path)
	var pids []int
	pid := 0
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSuffix(line, "\n")
		if id, ok := strings.CutPrefix(line, "p"); ok {
			pid, _ = strconv.Atoi(id)
		} else if dir, ok := strings.CutPrefix(line, "n"); ok && pid > 0 &&
			(dir == path || strings.HasPrefix(dir, path+string(filepath.Separator))) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (r *Repo) heldDir() string { return filepath.Join(r.config.WorktreeRoot, ".held") }

// hold leaves an empty directory at path for pids and records them, with any
// live holder of an earlier checkout there. The record comes first: a
// directory without one would never be cleared.
func (r *Repo) hold(path string, pids []int) error {
	sum := sha256.Sum256([]byte(path))
	record := filepath.Join(r.heldDir(), hex.EncodeToString(sum[:8]))
	if _, earlier, err := readHeld(record); err == nil {
		pids = append(slices.Clone(pids), earlier...)
	}
	lines := []string{path}
	for _, pid := range pids {
		lines = append(lines, strconv.Itoa(pid))
	}
	if err := os.MkdirAll(r.heldDir(), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(record, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		return err
	}
	return os.MkdirAll(path, 0755)
}

// readHeld returns a record's path and those of its holders still running. A
// pid reused by an unrelated process only delays the clearing.
func readHeld(record string) (path string, alive []int, err error) {
	data, err := os.ReadFile(record)
	if err != nil {
		return "", nil, err
	}
	path, rest, _ := strings.Cut(string(data), "\n")
	if !filepath.IsAbs(path) {
		return "", nil, fmt.Errorf("no path in %s", record)
	}
	for field := range strings.FieldsSeq(rest) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			alive = append(alive, pid)
		}
	}
	return path, alive, nil
}

// releaseHeld removes the empty directories whose holders have all exited.
// One that a new checkout or anyone's files now fill stays, unrecorded.
func (r *Repo) releaseHeld() {
	entries, _ := os.ReadDir(r.heldDir())
	for _, e := range entries {
		record := filepath.Join(r.heldDir(), e.Name())
		path, alive, err := readHeld(record)
		if err != nil || len(alive) > 0 {
			continue
		}
		if syscall.Rmdir(path) == nil {
			r.removeEmptyParents(path)
		}
		os.Remove(record)
	}
}
