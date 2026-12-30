//go:build !unix

package encode

import (
	"io/fs"
	"os"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// deviceOf cannot answer on a platform without stat device numbers, so the
// work dir is simply never used. See sameFilesystem.
func deviceOf(fs.FileInfo) (uint64, bool) { return 0, false }

func linkCount(fs.FileInfo) uint64 { return 1 }

func adoptOwnership(path string, src fs.FileInfo) (decide.Note, bool) {
	if err := os.Chmod(path, src.Mode().Perm()); err != nil {
		return decide.Note{Level: decide.NoteWarning, Code: NoteOwnerMode,
			Text: "could not set permissions on the replacement: " + err.Error()}, true
	}
	return decide.Note{}, false
}
