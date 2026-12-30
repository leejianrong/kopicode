package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/leejianrong/kopicode/internal/parse"
	"github.com/leejianrong/kopicode/internal/permission"
	"github.com/leejianrong/kopicode/internal/tools"
)

// The flat todo tool (ADR-0034 decision 4, KOP-257). One call carries the whole
// list and replaces the last, so there is no add/remove bookkeeping to get
// wrong. The list lives nowhere but in the journal: the call is an ordinary
// ToolCall and ToolResult, and what the REPL shows is derived from the call.

// ToolTodo is the todo tool's name.
const ToolTodo = "todo"

const (
	todoMaxItems = 50
	todoMaxText  = 200
)

const todoSchema = `{"type":"object","properties":{"items":{"type":"array","description":"The whole list, in order. It replaces the previous list.","items":{"type":"object","properties":{"text":{"type":"string","description":"One short step."},"status":{"type":"string","enum":["pending","in_progress","done"]}},"required":["text","status"]}}},"required":["items"]}`

type todoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// parseTodo reads and checks a todo call's arguments. The error is what the model
// is told, so it says what to change.
func parseTodo(raw json.RawMessage) ([]todoItem, error) {
	var a struct {
		Items []todoItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("todo: arguments must be {\"items\": [{\"text\": ..., \"status\": ...}]}: %w", err)
	}
	if len(a.Items) > todoMaxItems {
		return nil, fmt.Errorf("todo: %d items; at most %d, so keep the list to the steps that matter", len(a.Items), todoMaxItems)
	}
	active := 0
	for i, it := range a.Items {
		switch it.Status {
		case "pending", "done":
		case "in_progress":
			active++
		default:
			return nil, fmt.Errorf("todo: item %d has status %q; it must be pending, in_progress or done", i+1, it.Status)
		}
		if strings.TrimSpace(it.Text) == "" {
			return nil, fmt.Errorf("todo: item %d has no text", i+1)
		}
		if len(it.Text) > todoMaxText {
			return nil, fmt.Errorf("todo: item %d is %d bytes; keep each item under %d", i+1, len(it.Text), todoMaxText)
		}
	}
	if active > 1 {
		return nil, fmt.Errorf("todo: %d items are in_progress; at most one at a time", active)
	}
	return a.Items, nil
}

// renderTodo is the checklist the model is shown back and the REPL prints.
func renderTodo(items []todoItem) string {
	if len(items) == 0 {
		return "(empty list)"
	}
	var b strings.Builder
	for i, it := range items {
		mark := "[ ]"
		switch it.Status {
		case "done":
			mark = "[x]"
		case "in_progress":
			mark = "[>]"
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(mark + " " + it.Text)
	}
	return b.String()
}

// TodoDisplay renders a todo call's arguments for a surface, or "" when they do
// not parse. Derived from the journaled call, never stored.
func TodoDisplay(raw json.RawMessage) string {
	items, err := parseTodo(raw)
	if err != nil {
		return ""
	}
	return renderTodo(items)
}

func todoEntry() toolEntry {
	schema := parse.Schema{
		Name:          ToolTodo,
		Description:   "Keep a short checklist of the steps for the task. Each call sends the whole list and replaces the last one; mark one item in_progress, and done when finished. Use it for tasks with several steps, not for a one-line change.",
		Opaque:        true,
		RawParameters: json.RawMessage(todoSchema),
	}
	return toolEntry{
		name:    ToolTodo,
		op:      permission.OperationRead,
		schema:  schema,
		newArgs: func() any { return new(mcpArgs) },
		action:  func(any, string, *permission.Action) {},
		run: func(_ context.Context, _ *Engine, _ int, _ string, args any) (toolOutcome, error) {
			return runTodo(args.(*mcpArgs).raw), nil
		},
	}
}

// runTodo reports a bad list as the tool's own failure: it is the model's to fix,
// not a fault of the harness.
func runTodo(raw json.RawMessage) toolOutcome {
	items, err := parseTodo(raw)
	if err != nil {
		return toolOutcome{output: err.Error(), err: &tools.Error{Tool: ToolTodo, Fault: tools.FaultTask, Detail: err.Error()}}
	}
	return toolOutcome{output: "todo list recorded:\n" + renderTodo(items)}
}
