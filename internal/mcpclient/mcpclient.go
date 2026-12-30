// Package mcpclient is a stdio client for external MCP servers (ADR-0046,
// KOP-263): it starts a server the person declared, learns its tools once, and
// calls them. It knows nothing of consent, the journal or the model; the engine
// puts the gate in front of Call and records what happens.
//
// Newline-delimited JSON-RPC 2.0 over the server's stdin and stdout, which is the
// stdio transport of the Model Context Protocol. Only what a tool-calling client
// needs is spoken: initialize, notifications/initialized, tools/list (following
// nextCursor) and tools/call. A request the server makes of the client (ping,
// roots, sampling) is answered, never acted on: ping gets an empty result and
// anything else a method-not-found error. HTTP, OAuth, resources and prompts are
// out of scope.
package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leejianrong/kopicode/internal/procgroup"
)

// ProtocolVersion is the revision this client asks for. A server that answers
// with another one it supports is accepted: the three calls used here are the
// same in 2024-11-05, 2025-03-26 and 2025-06-18.
const ProtocolVersion = "2025-06-18"

const (
	startTimeout = 30 * time.Second
	// DefaultCallTimeout bounds one tools/call.
	DefaultCallTimeout = 120 * time.Second
	// maxMessageBytes bounds one JSON-RPC line. A larger one is a protocol
	// failure, loudly, not a clipped reply.
	maxMessageBytes = 16 << 20
	stderrKeep      = 4 << 10
)

// nameRE is what a server or tool name may contain: the model sees them joined
// as mcp__<server>__<tool>, and a name outside this set is refused, not rewritten.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidName reports whether s can be a server or tool name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ServerConfig is one declared server.
type ServerConfig struct {
	// Name is the server's name in mcp.json.
	Name string `json:"name"`
	// Command is argv, never a shell string.
	Command []string `json:"command"`
	// Env names the variables, beyond the allowlist, that the server is given;
	// their values come from kopicode's own environment and are never recorded.
	Env []string `json:"env,omitempty"`
	// Tools, when non-empty, is the allowlist of this server's tool names to
	// expose; the others are dropped.
	Tools []string `json:"tools,omitempty"`
}

// Tool is one tool a server offers.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Result is what a tools/call returned, rendered for the model.
type Result struct {
	// Text is the result as the model is shown it: text blocks joined by a
	// newline, a marker for every block that is not text, and the structured
	// content when there was no text.
	Text string
	// IsError is the server's own isError flag: the tool ran and failed.
	IsError bool
	// Raw is the whole result object as the server sent it.
	Raw json.RawMessage
}

// Client is one started server.
type Client struct {
	cfg   ServerConfig
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan rpcMessage
	readErr error
	closed  bool

	done   chan struct{}
	stderr *tailBuffer

	serverName, serverVersion, protocol string
	tools                               []Tool
	dropped                             []string
	// ListChanged counts tools/list_changed notifications, which are ignored for
	// the rest of the session (ADR-0046 decision 4).
	listChanged atomic.Int64
}

// passEnv is what a server inherits, and nothing else, for the reason ADR-0036
// decision 7 gives for hooks: no provider key, and no GIT_DIR that would redirect
// git. A server that needs another variable names it in its `env` entry.
var passEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "TZ",
	"LANG", "LC_ALL", "LC_CTYPE", "LC_MESSAGES",
	"TMPDIR", "TEMP", "TMP",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"SystemRoot", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "ComSpec", "PATHEXT",
}

// serverEnv builds a server's environment: the allowlist plus the names the entry
// asks for, read through lookup.
func serverEnv(extra []string, lookup func(string) (string, bool)) []string {
	env := make([]string, 0, len(passEnv)+len(extra))
	seen := map[string]bool{}
	for _, name := range append(append([]string(nil), passEnv...), extra...) {
		if seen[name] {
			continue
		}
		seen[name] = true
		if v, ok := lookup(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// Start launches the server in dir, performs the handshake and lists its tools.
// lookup reads environment values (os.LookupEnv in production); nil means that.
func Start(ctx context.Context, dir string, cfg ServerConfig, lookup func(string) (string, bool)) (*Client, error) {
	if !ValidName(cfg.Name) {
		return nil, fmt.Errorf("mcpclient: server name %q must be letters, digits, _ and - only", cfg.Name)
	}
	if len(cfg.Command) == 0 || cfg.Command[0] == "" {
		return nil, fmt.Errorf("mcpclient: server %q has no command", cfg.Name)
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...) //nolint:gosec // argv the person declared in their own file (ADR-0046 decision 1).
	cmd.Dir = dir
	cmd.Env = serverEnv(cfg.Env, lookup)
	procgroup.Isolate(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcpclient: server %q: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcpclient: server %q: %w", cfg.Name, err)
	}
	c := &Client{cfg: cfg, cmd: cmd, stdin: stdin, pending: map[int64]chan rpcMessage{}, done: make(chan struct{}), stderr: &tailBuffer{max: stderrKeep}}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcpclient: server %q could not start: %w", cfg.Name, err)
	}
	go c.readLoop(bufio.NewReaderSize(stdout, 64<<10))

	sctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if err := c.handshake(sctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("mcpclient: server %q: %w%s", cfg.Name, err, c.stderrNote())
	}
	return c, nil
}

func (c *Client) stderrNote() string {
	if s := strings.TrimSpace(c.stderr.String()); s != "" {
		return "; its stderr ended: " + s
	}
	return ""
}

func (c *Client) handshake(ctx context.Context) error {
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "kopicode", "version": "0"},
	}, &init)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	c.serverName, c.serverVersion, c.protocol = init.ServerInfo.Name, init.ServerInfo.Version, init.ProtocolVersion
	if err := c.notify("notifications/initialized"); err != nil {
		return err
	}
	var cursor string
	for page := 0; page < 100; page++ {
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := c.request(ctx, "tools/list", params, &res); err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		c.tools = append(c.tools, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	c.filterTools()
	return nil
}

// filterTools drops tools whose name cannot be exposed and, when the entry has an
// allowlist, every tool not on it. What was dropped is kept, never silent.
func (c *Client) filterTools() {
	allow := map[string]bool{}
	for _, n := range c.cfg.Tools {
		allow[n] = true
	}
	var kept []Tool
	for _, t := range c.tools {
		switch {
		case !ValidName(t.Name):
			c.dropped = append(c.dropped, t.Name+" (name not letters, digits, _ and -)")
		case len(allow) > 0 && !allow[t.Name]:
			c.dropped = append(c.dropped, t.Name+" (not in the entry's tools list)")
		default:
			kept = append(kept, t)
		}
	}
	c.tools = kept
}

// Name is the server's name in mcp.json.
func (c *Client) Name() string { return c.cfg.Name }

// Tools is the exposed tools, fixed at start.
func (c *Client) Tools() []Tool { return append([]Tool(nil), c.tools...) }

// Dropped lists the tools the server offered that were not exposed, with why.
func (c *Client) Dropped() []string { return append([]string(nil), c.dropped...) }

// Info is what the server reported about itself in the handshake.
func (c *Client) Info() (name, version, protocol string) {
	return c.serverName, c.serverVersion, c.protocol
}

// ListChanged is how many tools/list_changed notifications arrived and were ignored.
func (c *Client) ListChanged() int { return int(c.listChanged.Load()) }

// Call runs one tool. The arguments are sent as the model wrote them.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (Result, error) {
	exposed := false
	for _, t := range c.tools {
		if t.Name == tool {
			exposed = true
			break
		}
	}
	if !exposed {
		return Result{}, fmt.Errorf("mcpclient: server %q exposes no tool %q", c.cfg.Name, tool)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultCallTimeout)
	defer cancel()
	var raw json.RawMessage
	if err := c.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": args}, &raw); err != nil {
		return Result{}, fmt.Errorf("server %q tool %q: %w%s", c.cfg.Name, tool, err, c.stderrNoteIfDead())
	}
	return render(raw), nil
}

func (c *Client) stderrNoteIfDead() string {
	select {
	case <-c.done:
		return c.stderrNote()
	default:
		return ""
	}
}

// render turns a tools/call result into model-facing text.
func render(raw json.RawMessage) Result {
	var res struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			MimeType string          `json:"mimeType"`
			Data     string          `json:"data"`
			Resource json.RawMessage `json:"resource"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	out := Result{Raw: raw}
	if err := json.Unmarshal(raw, &res); err != nil {
		out.Text = string(raw)
		return out
	}
	out.IsError = res.IsError
	var parts []string
	for _, b := range res.Content {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "resource":
			parts = append(parts, "[resource content: "+string(b.Resource)+"]")
		default:
			parts = append(parts, fmt.Sprintf("[%s content not shown: %s, %d bytes encoded]", b.Type, orNone(b.MimeType), len(b.Data)))
		}
	}
	if len(parts) == 0 && len(res.StructuredContent) > 0 {
		parts = append(parts, string(res.StructuredContent))
	}
	out.Text = strings.Join(parts, "\n")
	return out
}

func orNone(s string) string {
	if s == "" {
		return "no mime type"
	}
	return s
}

// Close ends the server: stdin is closed, then the process group is killed if it
// has not exited. Safe to call more than once.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.stdin.Close()
	exited := make(chan struct{})
	go func() { _ = c.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		_, _ = procgroup.Kill(c.cmd)
		<-exited
	}
}

// --- JSON-RPC ---------------------------------------------------------------

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("server error %d: %s", e.Code, e.Message) }

func (c *Client) send(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) notify(method string) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method})
}

// request sends one request and waits for its response, decoding the result into
// out (a *json.RawMessage keeps it whole).
func (c *Client) request(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan rpcMessage, 1)
	c.mu.Lock()
	if c.readErr != nil {
		err := c.readErr
		c.mu.Unlock()
		return err
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return fmt.Errorf("writing to the server: %w", err)
	}
	select {
	case msg := <-ch:
		if msg.Error != nil {
			return msg.Error
		}
		if raw, ok := out.(*json.RawMessage); ok {
			*raw = msg.Result
			return nil
		}
		return json.Unmarshal(msg.Result, out)
	case <-c.done:
		c.mu.Lock()
		err := c.readErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("the server exited")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// readLoop decodes the server's lines until stdout closes.
func (c *Client) readLoop(r *bufio.Reader) {
	defer close(c.done)
	for {
		line, err := readLine(r)
		if len(bytes.TrimSpace(line)) > 0 {
			c.handle(line)
		}
		if err != nil {
			c.mu.Lock()
			if c.readErr == nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("the server closed its output")
				}
				c.readErr = err
			}
			c.mu.Unlock()
			return
		}
	}
}

// readLine reads one line of at most maxMessageBytes.
func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		buf = append(buf, chunk...)
		if len(buf) > maxMessageBytes {
			return nil, fmt.Errorf("a server message is longer than %d bytes", maxMessageBytes)
		}
		if err != nil || !isPrefix {
			return buf, err
		}
	}
}

func (c *Client) handle(line []byte) {
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return // not JSON-RPC: servers sometimes print; ignored, and stderr is where diagnostics belong.
	}
	switch {
	case msg.Method != "" && msg.ID != nil: // a request from the server
		if msg.Method == "ping" {
			_ = c.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
			return
		}
		_ = c.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "kopicode does not support " + msg.Method}})
	case msg.Method != "": // a notification
		if msg.Method == "notifications/tools/list_changed" {
			c.listChanged.Add(1)
		}
	case msg.ID != nil: // a response
		var id int64
		if err := json.Unmarshal(*msg.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		c.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
