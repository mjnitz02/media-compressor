//go:build unix

package encode

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// deviceOf returns the filesystem device a file lives on.
func deviceOf(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	// Dev is int32 on darwin and uint64 on linux; the value is only ever
	// compared with another one from the same call, so the conversion is
	// safe on both.
	return uint64(st.Dev), true
}

// linkCount returns how many directory entries point at this file. More than
// one means an *arr stack (or anything else) hardlinked it, and replacing this
// path leaves the other link holding the old data.
func linkCount(info fs.FileInfo) uint64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 1
	}
	return uint64(st.Nlink)
}

// adoptOwnership gives the temp file the mode and owner of the file it is
// about to replace, and returns a note if it could not.
//
// Without this, every processed file silently takes on the container's umask
// and uid. On an Unraid box where Plex, the *arr stacks and SMB all read the
// same share, a file that turns up as 0600 root:root is a support call.
//
// Neither failure is worth abandoning a verified encode over -- the file is
// correct, only its metadata is not -- so both are reported rather than
// returned as errors. Both are warnings: the file on disk now has the wrong
// metadata. Running as the uid that owns the library makes the chown a
// same-owner one the kernel always allows, so a failure means either PUID/PGID
// do not match the library, or this one file was owned by somebody unexpected.
func adoptOwnership(path string, src fs.FileInfo) (decide.Note, bool) {
	if err := os.Chmod(path, src.Mode().Perm()); err != nil {
		return decide.Note{Level: decide.NoteWarning, Code: NoteOwnerMode, Text: fmt.Sprintf(
			"could not set permissions %v on the replacement: %v", src.Mode().Perm(), err)}, true
	}
	st, ok := src.Sys().(*syscall.Stat_t)
	if !ok {
		return decide.Note{}, false
	}
	if err := os.Chown(path, int(st.Uid), int(st.Gid)); err != nil {
		return decide.Note{Level: decide.NoteWarning, Code: NoteOwnerChown, Text: fmt.Sprintf(
			"could not set owner %d:%d on the replacement: %v", st.Uid, st.Gid, err)}, true
	}
	return decide.Note{}, false
}
