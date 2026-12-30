package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The direct Anthropic provider (ADR-0049, KOP-253): the Messages API, spoken to
// api.anthropic.com with the person's own API key. It satisfies engine.Provider
// structurally, like [Client] and [CodexClient].
//
// What is built from Anthropic's documented shapes and has **not** been checked
// against the live service (no key was available when it was written): the
// request body, the header pair, and the stream events listed on
// [anthropicDecoder]. The fixtures under testdata/anthropic are written from the
// documentation and say so.

// AnthropicBaseURL is the API root.
const AnthropicBaseURL = "https://api.anthropic.com"

// AnthropicVersion is the `anthropic-version` header value the client sends.
const AnthropicVersion = "2023-06-01"

// anthropicDefaultMaxTokens is sent when the request names no limit: the Messages
// API requires max_tokens, unlike chat completions.
const anthropicDefaultMaxTokens = 8192

const messagesPath = "/v1/messages"

// AnthropicClient is the provider for a direct Anthropic API key. The key is read
// in one place, the HTTP request builder.
//
// A failed request is returned as the plain [APIError] with the whole body, not
// retried. A stream that goes silent or breaks after it opened is asked for again
// within [DefaultStreamAttempts], each retry journaled, as for [CodexClient].
type AnthropicClient struct {
	key        APIKey
	baseURL    string
	http       *http.Client
	clock      Clock
	retry      Retry
	log        *slog.Logger
	onRetry    RetryObserver
	streamIdle time.Duration

	mu   sync.Mutex
	rand Rand
}

// AnthropicOption configures an [AnthropicClient].
type AnthropicOption func(*AnthropicClient)

// WithAnthropicBaseURL points the client at another root, for tests.
func WithAnthropicBaseURL(u string) AnthropicOption {
	return func(c *AnthropicClient) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithAnthropicHTTPClient replaces the HTTP client, for tests.
func WithAnthropicHTTPClient(h *http.Client) AnthropicOption {
	return func(c *AnthropicClient) { c.http = h }
}

// WithAnthropicRetryObserver sets the callback notified once per stream retry.
func WithAnthropicRetryObserver(obs RetryObserver) AnthropicOption {
	return func(c *AnthropicClient) { c.onRetry = obs }
}

// WithAnthropicStreamIdleTimeout sets the silence limit; zero keeps
// [DefaultStreamIdleTimeout] and a negative value removes it.
func WithAnthropicStreamIdleTimeout(d time.Duration) AnthropicOption {
	return func(c *AnthropicClient) { c.streamIdle = d }
}

// WithAnthropicLogger sends the retry diagnostics to lg. Nil is ignored.
func WithAnthropicLogger(lg *slog.Logger) AnthropicOption {
	return func(c *AnthropicClient) {
		if lg != nil {
			c.log = lg
		}
	}
}

// WithAnthropicRetry replaces the backoff policy; 1 attempt turns stream retries off.
func WithAnthropicRetry(r Retry) AnthropicOption { return func(c *AnthropicClient) { c.retry = r } }

// NewAnthropicClient builds a client. An empty key is refused: a client without a
// credential fails every request with a 401 that reads like a provider problem.
func NewAnthropicClient(key APIKey, opts ...AnthropicOption) (*AnthropicClient, error) {
	if key.IsZero() {
		return nil, errors.New("provider: the Anthropic API key is empty")
	}
	c := &AnthropicClient{
		key: key, baseURL: AnthropicBaseURL, http: &http.Client{Transport: defaultTransport()},
		clock: RealClock{}, retry: DefaultRetry, log: slog.New(slog.DiscardHandler), rand: globalRand{},
	}
	for _, o := range opts {
		o(c)
	}
	if c.streamIdle == 0 {
		c.streamIdle = DefaultStreamIdleTimeout
	}
	return c, nil
}

// String and GoString never include the key.
func (c *AnthropicClient) String() string   { return "provider.AnthropicClient{" + c.baseURL + "}" }
func (c *AnthropicClient) GoString() string { return c.String() }

// CloseIdleConnections closes the keep-alive connections this client holds.
func (c *AnthropicClient) CloseIdleConnections() { c.http.CloseIdleConnections() }

// Complete sends one request and returns the reply as a stream.
func (c *AnthropicClient) Complete(ctx context.Context, req Request) (*Stream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	body, err := encodeAnthropic(req)
	if err != nil {
		return nil, err
	}
	first, err := c.send(ctx, body)
	if err != nil {
		return nil, err
	}
	attempts := min(c.retry.maxAttempts(), DefaultStreamAttempts)
	if attempts <= 1 {
		return first, nil
	}
	return &Stream{rt: &resilient{
		ctx:      ctx,
		cur:      first,
		resend:   func(ctx context.Context) (*Stream, error) { return c.send(ctx, body) },
		attempts: attempts,
		delay:    c.delay,
		clock:    c.clock,
		observe:  c.onRetry,
		log:      c.log,
		turn:     req.Turn,
		attempt:  req.Attempt,
		tries:    1,
	}}, nil
}

func (c *AnthropicClient) delay(attempt int) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retry.Delay(attempt, c.rand)
}

func (c *AnthropicClient) send(ctx context.Context, body []byte) (*Stream, error) {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	stream, err := c.sendOn(ctx, attemptCtx, cancel, body)
	if err != nil {
		cancel(nil)
	}
	return stream, err
}

func (c *AnthropicClient) sendOn(ctx, attemptCtx context.Context, cancel context.CancelCauseFunc, body []byte) (*Stream, error) {
	httpReq, err := c.newHTTPRequest(attemptCtx, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(httpReq) //nolint:bodyclose // closed by drain on a failure and by Stream.Close on success.
	if err != nil {
		return nil, &TransportError{Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, drain(resp)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !isEventStream(ct) {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("provider: Anthropic answered 200 with content type %q, not an event stream", ct)
	}
	s := NewAnthropicStream(ctx, resp.Body)
	s.watchIdle(attemptCtx, cancel, max(c.streamIdle, 0))
	return s, nil
}

// newHTTPRequest builds the request. This is the only place the key is read.
func (c *AnthropicClient) newHTTPRequest(ctx context.Context, body []byte) (*http.Request, error) {
	url := c.baseURL + messagesPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("provider: building request for %s: %w", url, err)
	}
	req.Header.Set("x-api-key", c.key.reveal())
	req.Header.Set("anthropic-version", AnthropicVersion)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	return req, nil
}

// --- request body -----------------------------------------------------------

type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	System      []anthropicBlock   `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	Tools       []anthropicTool    `json:"tools,omitempty"`
	Stream      bool               `json:"stream"`
	Temperature float64            `json:"temperature"`
	TopP        float64            `json:"top_p,omitempty"`
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

// anthropicBlock is one content block: text, tool_use or tool_result.
type anthropicBlock struct {
	Type         string          `json:"type"`
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      string          `json:"content,omitempty"`
	CacheControl *cacheMarker    `json:"cache_control,omitempty"`
}

type cacheMarker struct {
	Type string `json:"type"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema ToolParameters `json:"input_schema"`
}

// encodeAnthropic renders a [Request] as a Messages-API body.
//
// System messages become the top-level `system` blocks. Tool results are
// `tool_result` blocks in a user message, and consecutive same-role messages are
// merged because the API wants one block list per turn of a role. The pin and the
// effort are not sent (a direct API has no routing, and its extended-thinking
// control is not the effort scale of the other routes).
func encodeAnthropic(req Request) ([]byte, error) {
	if req.ModelID == "" {
		return nil, errors.New("provider: request names no model")
	}
	w := anthropicRequest{
		Model: req.ModelID, Stream: true, Temperature: req.Sampling.Temperature,
		TopP: req.Sampling.TopP, MaxTokens: req.Sampling.MaxTokens, Messages: []anthropicMessage{},
	}
	if w.MaxTokens <= 0 {
		w.MaxTokens = anthropicDefaultMaxTokens
	}
	var marked map[int]bool
	if req.CacheControl {
		marked = cacheBreakpoints(req.Messages)
	}
	mark := func(i int) *cacheMarker {
		if marked[i] {
			return &cacheMarker{Type: "ephemeral"}
		}
		return nil
	}

	add := func(role string, blocks ...anthropicBlock) {
		if n := len(w.Messages); n > 0 && w.Messages[n-1].Role == role {
			w.Messages[n-1].Content = append(w.Messages[n-1].Content, blocks...)
			return
		}
		w.Messages = append(w.Messages, anthropicMessage{Role: role, Content: blocks})
	}
	for i, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if m.Content != "" {
				w.System = append(w.System, anthropicBlock{Type: "text", Text: m.Content, CacheControl: mark(i)})
			}
		case RoleUser:
			add("user", anthropicBlock{Type: "text", Text: m.Content, CacheControl: mark(i)})
		case RoleAssistant:
			var blocks []anthropicBlock
			if m.Content != "" {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content, CacheControl: mark(i)})
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(argumentsText(tc.Arguments))
				if !json.Valid(input) || len(bytes.TrimSpace(input)) == 0 || bytes.TrimSpace(input)[0] != '{' {
					input = json.RawMessage("{}")
				}
				blocks = append(blocks, anthropicBlock{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: input})
			}
			if len(blocks) == 0 {
				blocks = []anthropicBlock{{Type: "text", Text: "…"}}
			}
			add("assistant", blocks...)
		case RoleTool:
			add("user", anthropicBlock{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Content})
		default:
			return nil, fmt.Errorf("provider: unknown message role %q", m.Role)
		}
	}
	for _, d := range RenderTools(req.Tools) {
		w.Tools = append(w.Tools, anthropicTool{
			Name: d.Function.Name, Description: d.Function.Description, InputSchema: d.Function.Parameters,
		})
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(w); err != nil {
		return nil, fmt.Errorf("provider: encoding request: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// --- stream -----------------------------------------------------------------

// ErrAnthropicFailure reports a stream Anthropic ended with an `error` event.
var ErrAnthropicFailure = errors.New("provider: Anthropic reported a failure")

// NewAnthropicStream reads a streamed Messages-API reply from an SSE body.
// [Stream.Transcript] returns the bytes as they arrived, event lines included.
func NewAnthropicStream(ctx context.Context, body io.Reader) *Stream {
	s := NewSSEStream(ctx, body, nil)
	s.anth = &anthropicDecoder{blocks: map[int]*anthropicOpen{}}
	return s
}

// anthropicDecoder folds Messages-API stream events into a reply. Events read
// (from the documentation): message_start, content_block_start,
// content_block_delta (text_delta, input_json_delta, thinking_delta;
// signature_delta is read and ignored), content_block_stop, message_delta,
// message_stop, ping and error. An event of any other type is ignored, so a new
// one loses nothing the finished blocks do not hold.
type anthropicDecoder struct {
	id, model  string
	stopReason string
	usage      anthropicUsage
	content    strings.Builder
	reasoning  strings.Builder
	calls      []ToolCall
	blocks     map[int]*anthropicOpen
	stopped    bool
}

// anthropicOpen is a content block that has started and not stopped.
type anthropicOpen struct {
	kind string // "text", "tool_use", "thinking"
	id   string
	name string
	args strings.Builder
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type anthropicEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string         `json:"id"`
		Model string         `json:"model"`
		Usage anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// line folds one SSE line and reports whether it carried a data event.
func (d *anthropicDecoder) line(line string) (deltas []Delta, sawData bool, err error) {
	switch {
	case line == "", strings.HasPrefix(line, sseCommentPrefix), strings.HasPrefix(line, "event:"):
		return nil, false, nil
	case !strings.HasPrefix(line, sseDataPrefix):
		return nil, false, fmt.Errorf("%w: line is neither an event, a %q line, an SSE comment nor blank: %q",
			ErrMalformedStream, sseDataPrefix, line)
	}
	if d.stopped {
		return nil, false, fmt.Errorf("%w: an event followed message_stop: %q", ErrMalformedStream, line)
	}
	var ev anthropicEvent
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, sseDataPrefix)), &ev); err != nil {
		return nil, true, fmt.Errorf("%w: decoding event: %w", ErrMalformedStream, err)
	}

	switch ev.Type {
	case "message_start":
		if m := ev.Message; m != nil {
			d.id, d.model, d.usage = m.ID, m.Model, m.Usage
		}
	case "content_block_start":
		if b := ev.ContentBlock; b != nil {
			d.blocks[ev.Index] = &anthropicOpen{kind: b.Type, id: b.ID, name: b.Name}
		}
	case "content_block_delta":
		blk := d.blocks[ev.Index]
		if blk == nil || ev.Delta == nil {
			return nil, true, nil
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				d.content.WriteString(ev.Delta.Text)
				return []Delta{{Kind: DeltaContent, Text: ev.Delta.Text}}, true, nil
			}
		case "thinking_delta":
			if ev.Delta.Thinking != "" {
				d.reasoning.WriteString(ev.Delta.Thinking)
				return []Delta{{Kind: DeltaReasoning, Text: ev.Delta.Thinking}}, true, nil
			}
		case "input_json_delta":
			blk.args.WriteString(ev.Delta.PartialJSON)
		}
	case "content_block_stop":
		if blk := d.blocks[ev.Index]; blk != nil && blk.kind == "tool_use" {
			args := blk.args.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			d.calls = append(d.calls, ToolCall{ID: blk.id, Name: blk.name, Arguments: jsonString(args)})
		}
		delete(d.blocks, ev.Index)
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			d.stopReason = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			// The final output count; input and cache counts came with message_start.
			d.usage.OutputTokens = ev.Usage.OutputTokens
		}
	case "message_stop":
		d.stopped = true
	case "error":
		if ev.Error != nil {
			return nil, true, fmt.Errorf("%w: %s: %s", ErrAnthropicFailure, orUnknown(ev.Error.Type), orUnknown(ev.Error.Message))
		}
		return nil, true, fmt.Errorf("%w: an error event with no body", ErrAnthropicFailure)
	}
	return nil, true, nil
}

// reply builds the assembled reply. Prompt counts every input token, cached or
// not, because Usage.CacheRead and CacheWrite are subsets of it; Anthropic reports
// them beside input_tokens, not inside it. Cost stays nil: it is not reported.
func (d *anthropicDecoder) reply() Reply {
	u := d.usage
	prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	return Reply{
		ID:           d.id,
		ModelID:      d.model,
		FinishReason: d.finishReason(),
		Content:      d.content.String(),
		Reasoning:    d.reasoning.String(),
		ToolCalls:    d.calls,
		Usage: Usage{
			Prompt: prompt, Completion: u.OutputTokens, Total: prompt + u.OutputTokens,
			CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens,
		},
	}
}

// finishReason maps Anthropic's stop_reason onto the vocabulary the loop reads.
func (d *anthropicDecoder) finishReason() string {
	switch {
	case len(d.calls) > 0, d.stopReason == "tool_use":
		return "tool_calls"
	case d.stopReason == "max_tokens":
		return "length"
	case d.stopReason == "end_turn", d.stopReason == "stop_sequence", d.stopReason == "":
		return "stop"
	default:
		return d.stopReason
	}
}
