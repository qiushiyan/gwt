//go:build darwin

package worktree

import "golang.org/x/sys/unix"

// APFS clones a whole directory hierarchy in one clonefile call.
const cloneSupported = true

func clonePath(src, dst string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}

// fileFlags is a file's BSD flags (hidden, nodump, …), which a clone carries
// and Git's write never sets.
func fileFlags(st *unix.Stat_t) uint32 { return st.Flags }

func clearFlags(path string) error { return unix.Chflags(path, 0) }
