package engine_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
	"github.com/leejianrong/kopicode/internal/journal"
)

// notesRun drives n tool-calling turns then a closing reply, under a turn cap of
// maxTurns, and returns what the model was shown on each request and the harness.
func notesRun(t *testing.T, maxTurns, n int, prompt string, tweak func(*engine.Config)) (*recordingProvider, *harness) {
	t.Helper()
	var replies []scriptedReply
	for i := 0; i < n; i++ {
		replies = append(replies, scriptedReply{
			calls: []wireCall{nativeCall(fmt.Sprintf("call-%d", i+1), "list_dir", fmt.Sprintf(`{"path":".","pattern":"p%d"}`, i))},
			usage: wireUsage{Prompt: 10, Completion: 5, Total: 15},
		})
	}
	replies = append(replies, scriptedReply{text: "done.", usage: wireUsage{Prompt: 10, Completion: 5, Total: 15}})
	if tweak == nil {
		tweak = func(*engine.Config) {}
	}
	prov := script(t, replies, oneAttemptPerTurn(len(replies)))
	rec := &recordingProvider{inner: prov}
	h := newHarness(t, prov, map[string]string{"a.txt": "x\n"}, withProvider(rec), withMaxTurns(maxTurns), tweak)
	if _, err := h.eng.Run(t.Context(), prompt); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rec, h
}

const warnText = "left for this prompt"
const remindText = "kopicode reminder: your task for this prompt is: "

func TestTheTurnWarningFiresAtTheThresholdAndAtOne(t *testing.T) {
	rec, _ := notesRun(t, 6, 5, "tidy up", func(c *engine.Config) { c.Selection.Config.TurnWarning = 3 })
	if len(rec.requests) != 6 {
		t.Fatalf("%d requests, want 6", len(rec.requests))
	}
	for i := 0; i < len(rec.requests); i++ {
		got := strings.Count(told(rec, i), warnText)
		want := 0
		switch i {
		case 3: // after turn 3, 3 left
			want = 1
		case 4: // the 3 warning is still in history
			want = 1
		case 5: // after turn 5, 1 left: the earlier one plus this
			want = 2
		}
		if got != want {
			t.Errorf("request %d carries %d warnings, want %d:\n%s", i, got, want, told(rec, i))
		}
	}
	if !strings.Contains(told(rec, 3), "3 turns left") || !strings.Contains(told(rec, 5), "1 turn left") {
		t.Errorf("the counts are wrong:\n%s", told(rec, 5))
	}
}

func TestTheReminderRepeatsTheTaskEveryNTurnsAndClipsIt(t *testing.T) {
	long := strings.Repeat("é", 400) // 800 bytes
	rec, _ := notesRun(t, 8, 5, long, func(c *engine.Config) { c.Selection.Config.ReminderEvery = 2 })
	if strings.Contains(told(rec, 1), remindText+long[:10]) && strings.Count(told(rec, 1), remindText) != 0 {
		t.Error("a reminder came after turn 1; every 2 means turns 2 and 4")
	}
	if strings.Count(told(rec, 2), remindText) != 1 || strings.Count(told(rec, 4), remindText) != 2 {
		t.Errorf("reminders at the wrong turns: %d then %d", strings.Count(told(rec, 2), remindText), strings.Count(told(rec, 4), remindText))
	}
	i := strings.Index(told(rec, 2), remindText)
	rest := told(rec, 2)[i+len(remindText):]
	line := strings.SplitN(rest, "\n", 2)[0]
	if !strings.HasSuffix(line, "…") || len(line) > reminderCeiling {
		t.Errorf("the task was not clipped on a rune boundary to 500 bytes: %d bytes, %q…", len(line), line[len(line)-8:])
	}
}

const reminderCeiling = 500 + len("…")

func TestAWarningTurnDoesNotAlsoCarryAReminder(t *testing.T) {
	rec, _ := notesRun(t, 6, 5, "tidy up", func(c *engine.Config) {
		c.Selection.Config.TurnWarning = 4
		c.Selection.Config.ReminderEvery = 2
	})
	// Turn 2: 4 turns left, so the warning fires and the reminder that turn is skipped.
	if strings.Contains(told(rec, 2), remindText) {
		t.Errorf("a turn with a warning also carried a reminder:\n%s", told(rec, 2))
	}
	if !strings.Contains(told(rec, 2), "4 turns left") {
		t.Error("the warning did not fire at 4 left")
	}
}

func TestNothingIsAddedAndTheJournalIsUntouchedWhenOffOrOn(t *testing.T) {
	off, _ := notesRun(t, 6, 5, "tidy up", nil)
	for i := range off.requests {
		if s := told(off, i); strings.Contains(s, warnText) || strings.Contains(s, remindText) {
			t.Fatalf("request %d carries a note with both settings at 0", i)
		}
	}
	_, h := notesRun(t, 6, 5, "tidy up", func(c *engine.Config) {
		c.Selection.Config.TurnWarning = 3
		c.Selection.Config.ReminderEvery = 2
	})
	for _, ev := range h.events() {
		if tr, ok := ev.Payload.(journal.ToolResult); ok {
			if s := fmt.Sprint(tr.Output); strings.Contains(s, warnText) || strings.Contains(s, remindText) {
				t.Errorf("a note leaked into the journal: %q", s)
			}
		}
	}
}
