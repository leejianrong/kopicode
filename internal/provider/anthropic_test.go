package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func anthropicFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "anthropic", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func drainReply(t *testing.T, s *Stream) (Reply, string, string, error) {
	t.Helper()
	var content, reasoning strings.Builder
	for s.Next() {
		d := s.Delta()
		if d.Kind == DeltaReasoning {
			reasoning.WriteString(d.Text)
		} else {
			content.WriteString(d.Text)
		}
	}
	if err := s.Err(); err != nil {
		return Reply{}, content.String(), reasoning.String(), err
	}
	r, err := s.Reply()
	return r, content.String(), reasoning.String(), err
}

func TestAnthropicStreamAssemblesATextReplyWithCacheUsage(t *testing.T) {
	s := NewAnthropicStream(context.Background(), strings.NewReader(anthropicFixture(t, "text_turn.sse")))
	r, content, _, err := drainReply(t, s)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if content != "Hello, world." || r.Content != content || r.FinishReason != "stop" || r.ID != "msg_text1" || r.ModelID != "claude-test" {
		t.Errorf("reply = %+v, streamed %q", r, content)
	}
	// Prompt counts cached input too: 12 + 400 read + 100 written.
	want := Usage{Prompt: 512, Completion: 7, Total: 519, CacheRead: 400, CacheWrite: 100}
	if r.Usage != want {
		t.Errorf("usage = %+v, want %+v", r.Usage, want)
	}
}

func TestAnthropicStreamAssemblesAToolCallFromPartialJSON(t *testing.T) {
	s := NewAnthropicStream(context.Background(), strings.NewReader(anthropicFixture(t, "tool_call.sse")))
	r, content, reasoning, err := drainReply(t, s)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if reasoning != "I should read it." || content != "Reading a.txt." {
		t.Errorf("content %q reasoning %q", content, reasoning)
	}
	if r.FinishReason != "tool_calls" || len(r.ToolCalls) != 1 {
		t.Fatalf("finish %q, calls %+v", r.FinishReason, r.ToolCalls)
	}
	tc := r.ToolCalls[0]
	if tc.ID != "toolu_01" || tc.Name != "read_file" {
		t.Errorf("call = %+v", tc)
	}
	// The arguments take the shape the other providers' calls have: a JSON string
	// holding the JSON text, which the extractor reads.
	if got := argumentsText(tc.Arguments); got != `{"path": "a.txt"}` {
		t.Errorf("arguments = %q", got)
	}
}

func TestAnthropicStreamReportsAnErrorEventAndATruncatedStream(t *testing.T) {
	s := NewAnthropicStream(context.Background(), strings.NewReader(anthropicFixture(t, "error_midstream.sse")))
	_, _, _, err := drainReply(t, s)
	if !errors.Is(err, ErrAnthropicFailure) || !strings.Contains(err.Error(), "overloaded_error") {
		t.Errorf("error event: err = %v", err)
	}
	cut := anthropicFixture(t, "text_turn.sse")
	cut = cut[:strings.Index(cut, "event: message_delta")]
	_, _, _, err = drainReply(t, NewAnthropicStream(context.Background(), strings.NewReader(cut)))
	if !errors.Is(err, ErrStreamIncomplete) {
		t.Errorf("a stream with no message_stop: err = %v, want ErrStreamIncomplete", err)
	}
}

func TestEncodeAnthropicMapsRolesToolsAndCacheMarkers(t *testing.T) {
	msgs := []Message{
		{Role: RoleSystem, Content: "you are <kopicode>"},
		{Role: RoleUser, Content: "read a.txt"},
		{Role: RoleAssistant, Content: "ok", ToolCalls: []ToolCall{
			{ID: "t1", Name: "read_file", Arguments: jsonString(`{"path":"a.txt"}`)},
			{ID: "t2", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)},
		}},
		{Role: RoleTool, Content: "A", ToolCallID: "t1"},
		{Role: RoleTool, Content: "B", ToolCallID: "t2"},
	}
	off, err := encodeAnthropic(Request{ModelID: "claude-test", Messages: msgs, Effort: "high", Pin: Pin{Order: []string{"x"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"cache_control", "reasoning", "provider", "effort"} {
		if strings.Contains(string(off), banned) {
			t.Errorf("the body carries %q: %s", banned, off)
		}
	}
	var got struct {
		System    []map[string]any `json:"system"`
		MaxTokens int              `json:"max_tokens"`
		Stream    bool             `json:"stream"`
		Messages  []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(off, &got); err != nil {
		t.Fatal(err)
	}
	if got.MaxTokens != anthropicDefaultMaxTokens || !got.Stream || len(got.System) != 1 || got.System[0]["text"] != "you are <kopicode>" {
		t.Errorf("header fields wrong: %s", off)
	}
	if len(got.Messages) != 3 || got.Messages[0].Role != "user" || got.Messages[1].Role != "assistant" || got.Messages[2].Role != "user" {
		t.Fatalf("roles wrong (tool results must merge into one user message): %s", off)
	}
	asst := got.Messages[1].Content
	if len(asst) != 3 || asst[1]["type"] != "tool_use" || asst[1]["id"] != "t1" || asst[2]["name"] != "list_dir" {
		t.Errorf("assistant blocks wrong: %v", asst)
	}
	if in, _ := asst[1]["input"].(map[string]any); in["path"] != "a.txt" {
		t.Errorf("tool_use input not an object: %v", asst[1]["input"])
	}
	res := got.Messages[2].Content
	if len(res) != 2 || res[0]["type"] != "tool_result" || res[0]["tool_use_id"] != "t1" || res[1]["content"] != "B" {
		t.Errorf("tool results wrong: %v", res)
	}

	on, err := encodeAnthropic(Request{ModelID: "claude-test", Messages: msgs, CacheControl: true})
	if err != nil {
		t.Fatal(err)
	}
	// System and the last user or assistant text (the assistant's "ok") are marked;
	// a tool result never is.
	if n := strings.Count(string(on), `"cache_control":{"type":"ephemeral"}`); n != 2 {
		t.Errorf("%d cache markers, want 2: %s", n, on)
	}
}

func TestAnthropicClientSendsItsHeadersAndNeverTheOpenRouterKey(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "or-secret-do-not-send")
	var gotHeader http.Header
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader, gotPath = r.Header.Clone(), r.URL.Path
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, anthropicFixture(t, "text_turn.sse"))
	}))
	defer srv.Close()
	c, err := NewAnthropicClient(NewAPIKey("ak-test-123"), WithAnthropicBaseURL(srv.URL), WithAnthropicRetry(Retry{MaxAttempts: 1}))
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Complete(context.Background(), Request{ModelID: "claude-test", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := drainReply(t, s); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if gotPath != "/v1/messages" || gotHeader.Get("x-api-key") != "ak-test-123" || gotHeader.Get("anthropic-version") != AnthropicVersion {
		t.Errorf("path %q, headers %v", gotPath, gotHeader)
	}
	for k, v := range gotHeader {
		if strings.Contains(strings.Join(v, ""), "or-secret") {
			t.Errorf("the OpenRouter key reached Anthropic in header %s", k)
		}
	}
	if strings.Contains(c.String()+" "+(c.GoString()), "ak-test-123") {
		t.Error("the client prints its key")
	}
}

func TestAnthropicClientReturnsAnErrorStatusWithItsWholeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()
	c, _ := NewAnthropicClient(NewAPIKey("bad"), WithAnthropicBaseURL(srv.URL))
	_, err := c.Complete(context.Background(), Request{ModelID: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	var api *APIError
	if !errors.As(err, &api) || api.Status != 401 || !strings.Contains(api.Body, "authentication_error") {
		t.Errorf("err = %v", err)
	}
	if _, err := NewAnthropicClient(APIKey{}); err == nil {
		t.Error("an empty key was accepted")
	}
}
