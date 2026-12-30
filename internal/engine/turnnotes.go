package engine

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Turn-budget warnings and reminders (ADR-0034 decisions 2, 3 and 5, KOP-259).
//
// A model many turns into a prompt does not know how many it has left, and the
// task and the verify rule are a long way up the context. Two notes address it:
//
//   - the turn warning, when the turns left for this prompt reach
//     Config.TurnWarning and again at one;
//   - the reminder, every Config.ReminderEvery turns and once right after a
//     forced verification rejected the tree: the user's task, clipped, and one
//     line on the verify rule when it is forced.
//
// Both are appended to the last tool result of a turn on the wire only. The
// journal holds the result unmodified, and each note is a pure function of the
// turn count, the config and what the loop already knows, so a replay builds the
// same text. A resumed session carries no past notes and its counts restart. The
// note is new text at the tail of the next request, so the stable prefix a cache
// depends on is untouched. A turn that already carries a stall note or a turn
// warning does not also carry a reminder. 0 is off for both, which is every
// registered arm.

// reminderTaskBytes is how much of the user's task a reminder repeats.
const reminderTaskBytes = 500

// turnNoteState is what the notes remember within one prompt.
type turnNoteState struct {
	// prompt is the user's message for this prompt, verbatim.
	prompt string
	// used is the turns started so far in this prompt, including the current one.
	used int
	// remindNext asks for a reminder on the next turn's note, set when forced
	// verification rejects the tree.
	remindNext bool
}

// turnNote returns the note to append to the newest tool result of the turn that
// is being dispatched, or "". stalled says a stall note is already on this turn.
func (e *Engine) turnNote(stalled bool) string {
	cfg := e.cfg.Selection.Config
	st := &e.notes
	left := cfg.MaxTurns - st.used

	warn := cfg.TurnWarning > 0 && left >= 1 && (left == cfg.TurnWarning || left == 1)
	if warn {
		st.remindNext = false
		return fmt.Sprintf("kopicode: %d %s left for this prompt. If the change is made, run the verification now and finish; if not, say what is blocking you.",
			left, plural(left, "turn", "turns"))
	}
	if stalled {
		return ""
	}
	if cfg.ReminderEvery <= 0 || (st.used%cfg.ReminderEvery != 0 && !st.remindNext) {
		return ""
	}
	st.remindNext = false
	var b strings.Builder
	b.WriteString("kopicode reminder: your task for this prompt is: ")
	b.WriteString(clipBytes(st.prompt, reminderTaskBytes))
	if cfg.Verification.Forced {
		b.WriteString("\nVerification runs before you finish; the change is not done until it passes.")
	}
	return b.String()
}

// clipBytes shortens s to at most n bytes on a rune boundary, adding an ellipsis
// when it cut.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
