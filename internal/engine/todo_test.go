package engine_test

import (
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
	"github.com/leejianrong/kopicode/internal/journal"
)

func todoRun(t *testing.T, on bool, args string) (*recordingProvider, *harness) {
	t.Helper()
	replies := []scriptedReply{
		{calls: []wireCall{nativeCall("call-1", "todo", args)}, usage: wireUsage{Prompt: 10, Completion: 5, Total: 15}},
		{text: "done.", usage: wireUsage{Prompt: 10, Completion: 5, Total: 15}},
	}
	positions := oneAttemptPerTurn(2)
	if !on {
		positions = [][2]int{{1, 1}, {1, 2}}
	}
	prov := script(t, replies, positions)
	rec := &recordingProvider{inner: prov}
	h := newHarness(t, prov, map[string]string{"a.txt": "x\n"}, withProvider(rec), func(c *engine.Config) { c.Selection.Config.Todo = on })
	if _, err := h.eng.Run(t.Context(), "plan it"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rec, h
}

func TestTheTodoToolReplacesTheListAndIsJournaled(t *testing.T) {
	rec, h := todoRun(t, true, `{"items":[{"text":"read the code","status":"done"},{"text":"write the fix","status":"in_progress"},{"text":"run tests","status":"pending"}]}`)
	var offered bool
	for _, tool := range rec.requests[0].Tools {
		offered = offered || tool.Name == "todo"
	}
	if !offered {
		t.Fatal("todo was not offered with Todo on")
	}
	if !strings.Contains(told(rec, 1), "[x] read the code\n[>] write the fix\n[ ] run tests") {
		t.Errorf("the model was not shown the checklist:\n%s", told(rec, 1))
	}
	var parsed bool
	for _, ev := range h.events() {
		if p, ok := ev.Payload.(journal.ToolCallParsed); ok && p.Tool == "todo" {
			parsed = true
			if got := engine.TodoDisplay(p.Args); !strings.HasPrefix(got, "[x] read the code") {
				t.Errorf("display derived from the journaled call = %q", got)
			}
		}
	}
	if !parsed {
		t.Error("the call is not in the journal")
	}
}

func TestABadTodoListIsTheModelsToFix(t *testing.T) {
	rec, _ := todoRun(t, true, `{"items":[{"text":"a","status":"in_progress"},{"text":"b","status":"in_progress"}]}`)
	if !strings.Contains(told(rec, 1), "at most one at a time") {
		t.Errorf("the model was not told what to change:\n%s", told(rec, 1))
	}
}

func TestTodoIsNotOfferedByDefault(t *testing.T) {
	rec, _ := todoRun(t, false, `{"items":[]}`)
	for _, tool := range rec.requests[0].Tools {
		if tool.Name == "todo" {
			t.Error("todo was offered with Todo off")
		}
	}
}
