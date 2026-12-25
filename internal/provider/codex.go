package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/leejianrong/kopicode/internal/codexauth"
)

// CodexBaseURL is the ChatGPT/Codex backend's API root (ADR-0035,
// docs/research/2026-10-codex-backend-verification.md).
const CodexBaseURL = "https://chatgpt.com/backend-api/codex"

// responsesPath is the Responses endpoint under the base URL.
const responsesPath = "/responses"

// CodexClient is the provider for a ChatGPT/Codex subscription (ADR-0035). It
// satisfies engine.Provider structurally, like [Client], and keeps the same
// promise about credentials: the bearer token is read in one place, the HTTP
// request builder, and nowhere else in this file.
//
// A failed request is not retried. A 401, 403 or 429 comes back as a
// [CodexError] saying what to do (KOP-199), wrapping the [APIError] with the
// whole body; any other status is the plain [APIError]. A *stream* that goes silent
// or breaks after the backend opened it is a different case and is handled as
// [Client] handles it (KOP-224): ended after an idle limit, and asked for again
// within [DefaultStreamAttempts], each retry journaled.
//
// Sampling is not sent: the backend answers a `temperature` with a 400
// ("Unsupported parameter: temperature"), and a `previous_response_id` the same
// way, so history is always replayed in full with `store: false`
// (docs/research/2026-10-codex-backend-verification.md, §7).
type CodexClient struct {
	creds      codexauth.Credentials
	baseURL    string
	http       *http.Client
	clock      Clock
	retry      Retry
	log        *slog.Logger
	onRetry    RetryObserver
	streamIdle time.Duration // see [WithCodexStreamIdleTimeout]

	mu   sync.Mutex
	rand Rand
}

// CodexOption configures a [CodexClient].
type CodexOption func(*CodexClient)

// WithCodexBaseURL points the client at another root, for tests.
func WithCodexBaseURL(u string) CodexOption {
	return func(c *CodexClient) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithCodexHTTPClient replaces the HTTP client, for tests.
func WithCodexHTTPClient(h *http.Client) CodexOption {
	return func(c *CodexClient) { c.http = h }
}

// WithCodexRetryObserver sets the callback notified once per stream retry, as
// [WithRetryObserver] does for [Client]. Nil notifies nothing.
func WithCodexRetryObserver(obs RetryObserver) CodexOption {
	return func(c *CodexClient) { c.onRetry = obs }
}

// WithCodexStreamIdleTimeout sets how long an opened stream may send no data
// before the attempt is ended as [ErrStreamSilent] and asked for again. Zero keeps
// [DefaultStreamIdleTimeout]; a negative value removes the limit.
func WithCodexStreamIdleTimeout(d time.Duration) CodexOption {
	return func(c *CodexClient) { c.streamIdle = d }
}

// WithCodexLogger sends the stream retry diagnostics to lg. Nil is ignored.
func WithCodexLogger(lg *slog.Logger) CodexOption {
	return func(c *CodexClient) {
		if lg != nil {
			c.log = lg
		}
	}
}

// WithCodexRetry replaces the backoff policy; its MaxAttempts also caps the
// stream budget, and 1 turns stream retries off, as for [WithRetry].
func WithCodexRetry(r Retry) CodexOption {
	return func(c *CodexClient) { c.retry = r }
}

// WithCodexClock and WithCodexRand inject the backoff's sources of time and
// jitter, for tests.
func WithCodexClock(clock Clock) CodexOption { return func(c *CodexClient) { c.clock = clock } }
func WithCodexRand(r Rand) CodexOption       { return func(c *CodexClient) { c.rand = r } }

// NewCodexClient builds a client from a login read by [codexauth.Load].
func NewCodexClient(creds codexauth.Credentials, opts ...CodexOption) (*CodexClient, error) {
	if creds.AccessToken.IsZero() {
		return nil, errors.New("provider: the Codex credentials hold no access token")
	}
	c := &CodexClient{
		creds: creds, baseURL: CodexBaseURL, http: &http.Client{Transport: defaultTransport()},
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

// String and GoString never include the credential.
func (c *CodexClient) String() string   { return "provider.CodexClient{" + c.baseURL + "}" }
func (c *CodexClient) GoString() string { return c.String() }

// CloseIdleConnections closes the keep-alive connections this client holds.
func (c *CodexClient) CloseIdleConnections() { c.http.CloseIdleConnections() }

// Complete sends one request and returns the reply as a stream.
func (c *CodexClient) Complete(ctx context.Context, req Request) (*Stream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	body, err := encodeResponses(req)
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

// delay draws one backoff, serialising access to the jitter source.
func (c *CodexClient) delay(attempt int) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retry.Delay(attempt, c.rand)
}

// send makes one attempt, on a context of its own so the silence watch can end
// this read without cancelling the caller's (which would read as a Ctrl-C).
func (c *CodexClient) send(ctx context.Context, body []byte) (*Stream, error) {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	stream, err := c.sendOn(ctx, attemptCtx, cancel, body)
	if err != nil {
		cancel(nil)
	}
	return stream, err
}

func (c *CodexClient) sendOn(ctx, attemptCtx context.Context, cancel context.CancelCauseFunc, body []byte) (*Stream, error) {
	httpReq, err := c.newHTTPRequest(attemptCtx, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(httpReq) //nolint:bodyclose // closed by drain on a failure and by Stream.Close on success.
	if err != nil {
		// *url.Error names the method and URL and carries no headers.
		return nil, &TransportError{Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, classifyCodexError(drain(resp), resp.Header)
	}
	// The 200 observed live carried no content type at all, so an absent one is
	// not a refusal. A type that is present and is not an event stream (an HTML
	// challenge page, say) is, and is reported as such rather than as a malformed
	// stream; anything else goes to the decoder, which rejects a line that is not
	// an event, a data line, a comment or blank.
	if ct := resp.Header.Get("Content-Type"); ct != "" && !isEventStream(ct) {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("provider: the Codex backend answered 200 with content type %q, not an event stream", ct)
	}
	s := NewResponsesStream(ctx, resp.Body)
	s.watchIdle(attemptCtx, cancel, max(c.streamIdle, 0))
	return s, nil
}

// newHTTPRequest builds the request. This is the only place the credential is
// read.
func (c *CodexClient) newHTTPRequest(ctx context.Context, body []byte) (*http.Request, error) {
	url := c.baseURL + responsesPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("provider: building request for %s: %w", url, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.creds.AccessToken.Reveal())
	if !c.creds.AccountID.IsZero() {
		req.Header.Set("ChatGPT-Account-ID", c.creds.AccountID.Reveal())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	return req, nil
}

// responsesRequest is the Responses-API request body, as observed to work.
type responsesRequest struct {
	Model        string          `json:"model"`
	Instructions string          `json:"instructions"`
	Input        []any           `json:"input"`
	Tools        []responsesTool `json:"tools,omitempty"`
	Stream       bool            `json:"stream"`
	Store        bool            `json:"store"`
	// Reasoning carries the effort (KOP-255). Not verified against the live
	// subscription endpoint; see the README.
	Reasoning *responsesReasoning `json:"reasoning,omitempty"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

// responsesItem is a message in the history.
type responsesItem struct {
	Type    string             `json:"type"`
	Role    string             `json:"role"`
	Content []responsesContent `json:"content"`
}

// responsesCall echoes a call the model made, and responsesCallOutput answers it.
// Both were checked live: the model reads the output and answers from it, given
// the matching call_id.
type responsesCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesCallOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type responsesContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// responsesTool is a function tool: the same name, description and schema as the
// chat-completions definition, flattened one level.
type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  ToolParameters `json:"parameters"`
	Strict      bool           `json:"strict"`
}

// encodeResponses renders a [Request] as a Responses-API body.
//
// System messages become the top-level `instructions`, joined in order; the
// Responses API has no system role in `input`. The pin is ignored: a subscription
// has none, and the caller has already refused to treat the run as an arm.
func encodeResponses(req Request) ([]byte, error) {
	if req.ModelID == "" {
		return nil, errors.New("provider: request names no model")
	}
	w := responsesRequest{Model: req.ModelID, Stream: true, Store: false, Input: []any{}}

	var system []string
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			system = append(system, m.Content)
		case RoleUser:
			w.Input = append(w.Input, responsesItem{Type: "message", Role: "user",
				Content: []responsesContent{{Type: "input_text", Text: m.Content}}})
		case RoleAssistant:
			// An assistant turn that was only tool calls has no text item.
			if m.Content != "" || len(m.ToolCalls) == 0 {
				w.Input = append(w.Input, responsesItem{Type: "message", Role: "assistant",
					Content: []responsesContent{{Type: "output_text", Text: m.Content}}})
			}
			for _, tc := range m.ToolCalls {
				w.Input = append(w.Input, responsesCall{
					Type: "function_call", CallID: tc.ID, Name: tc.Name, Arguments: argumentsText(tc.Arguments),
				})
			}
		case RoleTool:
			w.Input = append(w.Input, responsesCallOutput{
				Type: "function_call_output", CallID: m.ToolCallID, Output: m.Content,
			})
		default:
			return nil, fmt.Errorf("provider: unknown message role %q", m.Role)
		}
	}
	w.Instructions = strings.Join(system, "\n\n")
	if req.Effort != "" {
		w.Reasoning = &responsesReasoning{Effort: req.Effort}
	}

	for _, d := range RenderTools(req.Tools) {
		w.Tools = append(w.Tools, responsesTool{
			Type: "function", Name: d.Function.Name, Description: d.Function.Description,
			Parameters: d.Function.Parameters,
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

// argumentsText turns a tool call's arguments into the string the Responses API
// carries them as. The loop holds them as the bytes that arrived: a JSON string
// holding the arguments object (what this client's own decoder produces, and what
// the chat path produces) or the bare object; the first is unquoted, the second
// sent as it is.
func argumentsText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "{}"
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return string(raw)
}
