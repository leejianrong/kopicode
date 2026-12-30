package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
)

// ADR-0049, KOP-253. A whole session runs through the Anthropic provider against a
// server that speaks the Messages stream: a tool call, then an answer. The stream
// text is hand-authored from the documented shapes (see
// internal/provider/testdata/anthropic/README.md), not recorded.

const anthToolUse = `event: message_start
data: {"type":"message_start","message":{"id":"m1","model":"claude-test","usage":{"input_tokens":20,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.txt\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`

const anthAnswer = `event: message_start
data: {"type":"message_start","message":{"id":"m2","model":"claude-test","usage":{"input_tokens":40,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a.txt holds hello."}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}

event: message_stop
data: {"type":"message_stop"}

`

func TestASessionRunsThroughTheAnthropicProviderAndTheKeyStaysOutOfTheRecord(t *testing.T) {
	const key = "ak-test-session-key-7781"
	t.Setenv(engine.AnthropicAPIKeyEnv, key)
	t.Setenv(engine.APIKeyEnv, "or-key-must-not-leave")

	var mu sync.Mutex
	var bodies []string
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		keys = append(keys, r.Header.Get("x-api-key")+"|"+r.Header.Get("Authorization"))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, anthToolUse)
			return
		}
		_, _ = io.WriteString(w, anthAnswer)
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	selection, err := engine.ResolveSelection(dir, engine.SelectionOverrides{Provider: engine.ProviderAnthropic, Model: "claude-test"})
	if err != nil {
		t.Fatalf("resolving: %v", err)
	}
	if !strings.HasPrefix(selection.Config.Name, "anthropic:") {
		t.Errorf("config name %q does not mark the run as unpinned", selection.Config.Name)
	}
	var out, errOut strings.Builder
	code := headless(context.Background(), "what is in a.txt?", &out, &errOut,
		engine.Options{Dir: dir, Selection: selection, ProviderBaseURL: srv.URL})
	if code != 0 {
		t.Fatalf("exit %d; stderr: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "a.txt holds hello.") {
		t.Errorf("the answer never reached the output: %s", out.String())
	}
	if len(bodies) != 2 {
		t.Fatalf("%d requests, want 2", len(bodies))
	}
	if keys[0] != key+"|" {
		t.Errorf("credentials sent = %q, want the Anthropic key in x-api-key and no Authorization", keys[0])
	}
	if !strings.Contains(bodies[1], `"tool_result"`) || !strings.Contains(bodies[1], "toolu_1") || !strings.Contains(bodies[1], "hello") {
		t.Errorf("the second request does not carry the tool result: %s", bodies[1])
	}

	// No key in any file the session left behind.
	err = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte(key)) || bytes.Contains(b, []byte("or-key-must-not-leave")) {
			t.Errorf("a key is in %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the session directory: %v", err)
	}
}

func TestAnthropicProviderNeedsAKeyAndAModelAndIsRefusedOnServe(t *testing.T) {
	t.Setenv(engine.AnthropicAPIKeyEnv, "")
	var stdout, stderr bytes.Buffer
	code := runPrint([]string{"--print", "--provider", "anthropic", "--model", "claude-test", t.TempDir(), "hi"}, &stdout, &stderr)
	if code != exitHarness || !strings.Contains(stderr.String(), "ANTHROPIC_API_KEY is not set") {
		t.Errorf("no key: exit %d, stderr: %s", code, stderr.String())
	}
	t.Setenv(engine.AnthropicAPIKeyEnv, "k")
	stdout.Reset()
	stderr.Reset()
	code = runPrint([]string{"--print", "--provider", "anthropic", t.TempDir(), "hi"}, &stdout, &stderr)
	if code != exitUsage || !strings.Contains(stderr.String(), "needs a model") {
		t.Errorf("no model: exit %d, stderr: %s", code, stderr.String())
	}
	stderr.Reset()
	if code := serveCmd([]string{"--provider", "anthropic"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("serve accepted --provider anthropic: exit %d", code)
	}
}
