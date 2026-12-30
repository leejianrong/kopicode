package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The tests run a real stdio server: this test binary, re-executed with
// KOPICODE_MCP_HELPER set, speaking just enough MCP.
func TestMain(m *testing.M) {
	if os.Getenv("KOPICODE_MCP_HELPER") != "" {
		helperServer()
		return
	}
	os.Exit(m.Run())
}

func helperServer() {
	in := bufio.NewReader(os.Stdin)
	out := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(os.Stdout, "%s\n", b)
	}
	fmt.Fprintln(os.Stdout, "this line is not JSON-RPC and must be ignored")
	fmt.Fprintln(os.Stderr, "helper diagnostic on stderr")
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			Params json.RawMessage  `json:"params"`
		}
		_ = json.Unmarshal(line, &req)
		if req.ID == nil {
			continue
		}
		reply := func(result any) { out(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) }
		switch req.Method {
		case "initialize":
			// Ask the client to ping us and announce a changed list before replying.
			out(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "ping"})
			out(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
			reply(map[string]any{"protocolVersion": "2025-03-26", "serverInfo": map[string]any{"name": "helper", "version": "9.9"}, "capabilities": map[string]any{"tools": map[string]any{}}})
		case "tools/list":
			var p struct{ Cursor string }
			_ = json.Unmarshal(req.Params, &p)
			if p.Cursor == "" {
				reply(map[string]any{"tools": []any{
					map[string]any{"name": "echo", "description": "echo text", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}},
					map[string]any{"name": "bad name", "inputSchema": map[string]any{"type": "object"}},
				}, "nextCursor": "p2"})
				continue
			}
			reply(map[string]any{"tools": []any{
				map[string]any{"name": "env", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "image", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "die", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			var p struct {
				Name      string
				Arguments map[string]any
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "echo":
				reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " + fmt.Sprint(p.Arguments["text"])}}})
			case "env":
				reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": "SECRET_X=" + os.Getenv("SECRET_X") + " OPENROUTER=" + os.Getenv("OPENROUTER_API_KEY") + " GITDIR=" + os.Getenv("GIT_DIR") + " CWD=" + mustWd()}}})
			case "image":
				reply(map[string]any{"content": []any{map[string]any{"type": "image", "mimeType": "image/png", "data": "AAAA"}}, "isError": true})
			case "die":
				os.Exit(3)
			}
		}
	}
}

func mustWd() string { d, _ := os.Getwd(); return d }

func start(t *testing.T, cfg ServerConfig) *Client {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Command = []string{exe}
	cfg.Env = append(cfg.Env, "KOPICODE_MCP_HELPER")
	t.Setenv("KOPICODE_MCP_HELPER", "1")
	c, err := Start(context.Background(), t.TempDir(), cfg, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestStartListsToolsFollowsCursorsAndRefusesBadNames(t *testing.T) {
	c := start(t, ServerConfig{Name: "h"})
	var names []string
	for _, tool := range c.Tools() {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "echo,env,image,die" {
		t.Errorf("tools = %v", names)
	}
	if d := c.Dropped(); len(d) != 1 || !strings.Contains(d[0], "bad name") {
		t.Errorf("dropped = %v", d)
	}
	if n, v, p := c.Info(); n != "helper" || v != "9.9" || p != "2025-03-26" {
		t.Errorf("info = %q %q %q", n, v, p)
	}
	time.Sleep(50 * time.Millisecond)
	if c.ListChanged() != 1 {
		t.Errorf("list_changed seen %d times, want 1 (and ignored)", c.ListChanged())
	}
}

func TestAnAllowlistNarrowsTheExposedTools(t *testing.T) {
	c := start(t, ServerConfig{Name: "h", Tools: []string{"echo"}})
	if len(c.Tools()) != 1 || c.Tools()[0].Name != "echo" {
		t.Errorf("tools = %+v", c.Tools())
	}
	if _, err := c.Call(context.Background(), "env", nil); err == nil || !strings.Contains(err.Error(), "exposes no tool") {
		t.Errorf("a tool off the allowlist was callable: %v", err)
	}
}

func TestCallRendersTextAndNonTextBlocks(t *testing.T) {
	c := start(t, ServerConfig{Name: "h"})
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || res.Text != "echo: hi" || res.IsError || len(res.Raw) == 0 {
		t.Fatalf("echo: %+v, %v", res, err)
	}
	res, err = c.Call(context.Background(), "image", nil)
	if err != nil || !res.IsError || !strings.Contains(res.Text, "image content not shown: image/png, 4 bytes") {
		t.Errorf("image: %+v, %v", res, err)
	}
}

func TestTheServerGetsAnAllowlistedEnvironmentAndTheSessionRoot(t *testing.T) {
	t.Setenv("SECRET_X", "named-so-passed")
	t.Setenv("OPENROUTER_API_KEY", "must-not-pass")
	t.Setenv("GIT_DIR", "/elsewhere")
	c := start(t, ServerConfig{Name: "h", Env: []string{"SECRET_X"}})
	res, err := c.Call(context.Background(), "env", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "SECRET_X=named-so-passed") || strings.Contains(res.Text, "must-not-pass") || strings.Contains(res.Text, "/elsewhere") {
		t.Errorf("environment leaked or missing: %s", res.Text)
	}
	if !strings.Contains(res.Text, "CWD=/") {
		t.Errorf("no working directory reported: %s", res.Text)
	}
}

func TestAServerThatDiesYieldsAnErrorNamingIt(t *testing.T) {
	c := start(t, ServerConfig{Name: "h"})
	_, err := c.Call(context.Background(), "die", nil)
	if err == nil || !strings.Contains(err.Error(), `server "h"`) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.Call(context.Background(), "echo", nil); err == nil {
		t.Error("a call after the server died succeeded")
	}
}

func TestStartRefusesBadNamesAndMissingCommands(t *testing.T) {
	if _, err := Start(context.Background(), t.TempDir(), ServerConfig{Name: "a b", Command: []string{"x"}}, nil); err == nil {
		t.Error("a name with a space was accepted")
	}
	if _, err := Start(context.Background(), t.TempDir(), ServerConfig{Name: "ok"}, nil); err == nil {
		t.Error("a server with no command was accepted")
	}
	if _, err := Start(context.Background(), t.TempDir(), ServerConfig{Name: "ok", Command: []string{"/no/such/binary"}}, nil); err == nil {
		t.Error("a missing binary was accepted")
	}
}
