package decide

// NoteLevel is how much attention a note deserves. It is decided where the
// note is raised and carried with it, never worked out afterwards by matching
// the text: the sentence is for a person, and a second place that reads
// meaning back out of it would drift from the first.
//
// The split is a log-level one, and most notes are the lowest level:
//
//   - info: standard processing happened, and here is why it came out
//     conservative. High volume, never surfaced by itself. The commonest note
//     in the system -- every audio track kept because the language tags look
//     untrustworthy -- fires on thousands of anime files and wants no action.
//   - notable: a rule overrode the configuration for this one file. Rare. A
//     count worth a periodic look, not an alarm.
//   - warning: something is now wrong on disk or in config. The UI groups
//     these by Code, because one wrong setting raises the same warning on
//     every file it touches.
type NoteLevel string

const (
	NoteInfo    NoteLevel = "info"
	NoteNotable NoteLevel = "notable"
	NoteWarning NoteLevel = "warning"
)

// The codes this package raises. A code names the cause, so that a thousand
// notes with one cause can be counted as one line.
const (
	// NoteTagsUntrusted: no audio track is in a primary language, so the
	// language tags were not acted on and every track was kept.
	NoteTagsUntrusted = "audio.tags-untrusted"

	// NoteLastTrackKept: the keep rules would have dropped every audio track,
	// so one was kept anyway rather than producing a silent file.
	NoteLastTrackKept = "audio.last-track-kept"
)

// Note is something worth recording about a file that did not change what was
// done to it.
type Note struct {
	Level NoteLevel
	Code  string
	Text  string
}

// String is the sentence, which is what a person reading a report wants.
func (n Note) String() string { return n.Text }
