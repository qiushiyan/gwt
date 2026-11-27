//go:build !darwin

package worktree

import "golang.org/x/sys/unix"

// Linux reflinks clone one file at a time (FICLONE); gwt checks out plainly there.
const cloneSupported = false

func clonePath(src, dst string) error { return errCloneUnsupported }

func fileFlags(*unix.Stat_t) uint32 { return 0 }

func clearFlags(string) error { return nil }

func setMode(path string, mode uint32) error { return unix.Chmod(path, mode) }
