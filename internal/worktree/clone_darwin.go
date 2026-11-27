//go:build darwin

package worktree

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// APFS clones a whole directory hierarchy in one clonefile call.
const cloneSupported = true

func clonePath(src, dst string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}

// fileFlags is a file's BSD flags (hidden, nodump, immutable…), which a clone
// carries and Git's write never sets.
func fileFlags(st *unix.Stat_t) uint32 { return st.Flags }

// clearFlags drops the BSD flags of path itself, never of a symlink's target.
func clearFlags(path string) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	return unix.Setattrlist(path, &attrs, binary.NativeEndian.AppendUint32(nil, 0), unix.FSOPT_NOFOLLOW)
}

// setMode sets path's permission bits without following a symlink.
func setMode(path string, mode uint32) error {
	return unix.Fchmodat(unix.AT_FDCWD, path, mode, unix.AT_SYMLINK_NOFOLLOW)
}
