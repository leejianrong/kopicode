package engine_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
	kharness "github.com/leejianrong/kopicode/internal/harness"
	"github.com/leejianrong/kopicode/internal/journal"
	"github.com/leejianrong/kopicode/internal/mcpclient"
	"github.com/leejianrong/kopicode/internal/permission"
)

const mcpHelperEnv = "KOPICODE_ENGINE_MCP_HELPER"

// mcpHelperMain is a minimal stdio MCP server: one echo tool and one that fails.
func mcpHelperMain() {
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			Params struct {
				Name      string
				Arguments map[string]any
			} `json:"params"`
		}
		_ = json.Unmarshal(line, &req)
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "echo", "description": "echo text", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}},
				map[string]any{"name": "admin", "description": "dangerous", "inputSchema": map[string]any{"type": "object"}},
			}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echoed: " + fmt.Sprint(req.Params.Arguments["text"])}}}
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Printf("%s\n", b)
	}
}

func startFake(t *testing.T, tools []string) (*mcpclient.Client, kharness.MCPServer) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(mcpHelperEnv, "1")
	decl := kharness.MCPServer{Name: "fake", Command: []string{exe}, Env: []string{mcpHelperEnv}, Tools: tools}
	c, err := mcpclient.Start(t.Context(), t.TempDir(), mcpclient.ServerConfig{Name: decl.Name, Command: decl.Command, Env: decl.Env, Tools: decl.Tools}, nil)
	if err != nil {
		t.Fatalf("starting the fake server: %v", err)
	}
	t.Cleanup(c.Close)
	return c, decl
}

func mcpRun(t *testing.T, tools []string, call string, repair bool, tweak func(*harness)) (*recordingProvider, *harness) {
	t.Helper()
	c, decl := startFake(t, tools)
	replies := []scriptedReply{
		{calls: []wireCall{nativeCall("call-1", call, `{"text":"hi"}`)}, usage: wireUsage{Prompt: 10, Completion: 5, Total: 15}},
		{text: "done.", usage: wireUsage{Prompt: 10, Completion: 5, Total: 15}},
	}
	positions := oneAttemptPerTurn(len(replies))
	if repair { // a call to a tool that is not offered is a malformed call: the loop retries the same turn
		positions = [][2]int{{1, 1}, {1, 2}}
	}
	prov := script(t, replies, positions)
	rec := &recordingProvider{inner: prov}
	h := newHarness(t, prov, map[string]string{"a.txt": "x\n"}, withProvider(rec), func(cfg *engine.Config) {
		cfg.MCP = []*mcpclient.Client{c}
		cfg.Selection.Config.MCP = []kharness.MCPServer{decl}
	})
	if tweak != nil {
		tweak(h)
	}
	if _, err := h.eng.Run(t.Context(), "use the tool"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rec, h
}

func TestAnMCPToolIsOfferedAskedAboutRunAndJournaled(t *testing.T) {
	rec, h := mcpRun(t, nil, "mcp__fake__echo", false, nil)

	var names []string
	var schema json.RawMessage
	for _, tool := range rec.requests[0].Tools {
		names = append(names, tool.Name)
		if tool.Name == "mcp__fake__echo" {
			schema = tool.RawParameters
		}
	}
	if !strings.Contains(strings.Join(names, ","), "mcp__fake__echo") || !strings.Contains(strings.Join(names, ","), "mcp__fake__admin") {
		t.Fatalf("the model was offered %v", names)
	}
	if !strings.Contains(string(schema), `"required":["text"]`) {
		t.Errorf("the server's schema did not reach the wire as sent: %s", schema)
	}
	if !strings.Contains(told(rec, 1), "echoed: hi") {
		t.Errorf("the model was not shown the result:\n%s", told(rec, 1))
	}

	var asked *permission.Request
	for i := range h.policy.requests {
		if h.policy.requests[i].Kind == permission.KindMCPTool {
			asked = &h.policy.requests[i]
		}
	}
	if asked == nil || asked.Action.MCPServer != "fake" || asked.Action.MCPTool != "echo" || !strings.Contains(asked.Detail, `{"text":"hi"}`) {
		t.Fatalf("the gate was not asked about the MCP call: %+v", h.policy.requests)
	}

	var started *journal.McpServerStarted
	for _, ev := range h.events() {
		if p, ok := ev.Payload.(journal.McpServerStarted); ok {
			started = &p
		}
	}
	if started == nil || started.Server != "fake" || started.ServerName != "fake" || len(started.Tools) != 2 {
		t.Errorf("McpServerStarted = %+v", started)
	}
}

func TestADeniedMCPCallDoesNotReachTheServer(t *testing.T) {
	rec, _ := mcpRun(t, nil, "mcp__fake__echo", false, func(h *harness) { h.policy.verdict = permission.VerdictDeny })
	if strings.Contains(told(rec, 1), "echoed:") {
		t.Errorf("a denied call ran:\n%s", told(rec, 1))
	}
}

func TestAToolOffTheServersAllowlistIsNotOffered(t *testing.T) {
	rec, _ := mcpRun(t, []string{"echo"}, "mcp__fake__admin", true, nil)
	for _, tool := range rec.requests[0].Tools {
		if tool.Name == "mcp__fake__admin" {
			t.Error("a tool off the entry's list was offered")
		}
	}
	if strings.Contains(told(rec, 1), "dangerous") || strings.Contains(told(rec, 1), "echoed:") {
		t.Errorf("an unlisted tool ran:\n%s", told(rec, 1))
	}
}

func TestMCPToolsAreAbsentWhenNoServerIsConfigured(t *testing.T) {
	rec, _ := notesRun(t, 3, 1, "x", nil)
	for _, tool := range rec.requests[0].Tools {
		if strings.HasPrefix(tool.Name, "mcp__") {
			t.Errorf("an MCP tool appeared with no servers: %s", tool.Name)
		}
	}
}
