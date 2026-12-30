package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sessioncore "github.com/leejianrong/kopicode/cmd/kopicode/session"
	"github.com/leejianrong/kopicode/internal/engine"
)

// `kopicode serve` — the resident session surface,
// docs/adr/0013-agent-controlled-resident-session-surface.md decisions 1, 2, 4
// and 5.
//
// # What it is
//
// A fourth rendering of the one engine (repl, run --print, serve), for a
// consumer neither of the others fits: another agentic harness — cuttlefish,
// hermes, openclaw, or a Claude Code session — that spawns kopicode as a child
// process and drives it over stdio, holding one process open across a sequence
// of tasks rather than paying process-startup cost per task and rather than
// restarting to get the next turn. The orchestrator owns the child's
// stdin/stdout, so the OS's own process-ownership model is the access control
// and there is no connection to authenticate (ADR-0013 decision 1). `--listen
// <socket>` (ADR-0030, serve_listen.go) is the second transport, for a client
// that must be able to restart without ending its sessions; the socket's mode
// 0600 is its access control, and stdio stays the default.
//
// # The wire: newline-delimited JSON-RPC 2.0 (decision 2)
//
// One JSON message per line. A request carries `id`/`method`/`params` and gets a
// response carrying the same `id` and either `result` or `error`; a server →
// client notification carries no `id` and expects no reply. This reuses
// `run --print`'s NDJSON discipline rather than adding LSP's Content-Length
// framing — the same binary should not carry two incompatible conventions.
//
//	--> {"jsonrpc":"2.0","id":1,"method":"session.start","params":{"session":"s1","dir":"/repo","prompt":"fix the test"}}
//	<-- {"jsonrpc":"2.0","method":"session.event","params":{"session":"s1","event":{"kind":"session_started",...}}}
//	<-- {"jsonrpc":"2.0","method":"session.event","params":{"session":"s1","event":{...}}}
//	<-- {"jsonrpc":"2.0","id":1,"result":{"session":"s1","record":"/repo/.kopicode/sessions/s1","stop":"completed","exit_code":0,"turns":1}}
//
// # The three methods (decision 3)
//
//   - session.start — params {session, dir, prompt, model?, harness?}. Opens a
//     session on the given working tree with engine.Open, keyed by the
//     caller-supplied `session` id, and runs the first turn with `prompt`. The
//     id is the caller's so it can cancel a turn whose start has not yet
//     returned. An optional `resume` names an earlier session's journal id to
//     continue instead of starting fresh (KOP-207).
//   - session.submit — params {session, prompt}. Queues the next turn on an
//     already-open session; it never fails because a turn is already running —
//     the turn waits its place in the session's queue.
//   - session.cancel — params {session}. Cancels that session's in-flight turn's
//     context, the identical mechanism the REPL's Ctrl-C drives; it does not
//     end the session, which stays open for further submits.
//
//   - session.handoff — params {session, goal?}. Drafts a handoff document
//     (ADR-0026) for an open session: one model call with no tools, queued
//     behind the turns already accepted, cancellable with session.cancel. The
//     session is left as it was. The result carries the document and the path of
//     its projection file; start the next session with session.start's handoff.
//
//   - server.sessions — no params. The session table (ADR-0030): each open
//     session's state (idle, running, awaiting_consent, awaiting_answer, ended),
//     turn, last event time, usage, last stop and the id of the request it waits
//     on, read from the live table rather than rebuilt from the journal.
//   - server.shutdown — no params. Closes every open session, then answers
//     {shutdown, sessions_closed} and ends the process (ADR-0030).
//   - session.events — params {session, after_seq?, limit?}. The journal's events
//     after a seq, blob-aware, for a client that missed some. Every
//     session.event notification carries its seq for this.
//
//   - session.close — params {session}. Ends that one session while the process
//     stays up (KAN-1795): the close queues behind any turns already accepted, so
//     they run to completion first (session.cancel first for an immediate end),
//     then the session's SessionEnded is written and announced, its working-tree
//     lock is released and its id is free to start again. New submits after a
//     close is accepted are refused. Without it a session lives until the serve
//     process shuts down (stdin closes) and SessionEnded — the only event whose
//     text carries the failure — arrives only then.
//
// # Concurrency: a per-session queue, sessions run concurrently (KAN-1030)
//
// Each open session has one worker goroutine draining its own FIFO queue, so a
// session's turns serialize — two turns of one session can never race
// internal/engine/context.go's Assembler, which is documented as belonging to
// one loop — while different sessions' workers run truly concurrently, the model
// internal/bench already proves at scale across worktrees. engine.Open, by
// contrast, runs inline on the read loop: it is a fast local step (a
// non-blocking flock, a journal and a tool root) that touches no Assembler, so
// serialising the Opens costs nothing and the read loop stays free during the
// turns, which is what keeps a turn cancellable while it runs.
//
// session.cancel targets the turn running *now* and only that turn: the worker
// installs each turn's own cancel handle as it dequeues, so a cancel never lands
// on a stale one, and a turn still queued behind the running one is untouched —
// it runs in its place and returns its own result, cancellable once it reaches
// the front. The wire carries only a session id, no turn id, so "the in-flight
// turn" is the one coherent target, and it is the REPL's Ctrl-C exactly.
//
// A start whose working tree is already held by another live session is refused
// with engine.ErrSessionLocked (internal/lock's one-session-per-working-tree
// rule), surfaced as codeSessionLocked rather than the generic open failure.
//
// # Credentials: unchanged (decision 4)
//
// OPENROUTER_API_KEY is read once from the serve process's environment, by
// engine.Open exactly as every other invocation reads it. The wire protocol
// carries no credential and no per-session override: a value that varied per
// request would reopen ADR-0007 decision 6's hash-preimage discipline and the
// API-key redaction discipline for a brand-new path, with no caller needing it.
//
// # Permissions: a required per-session consent_mode (ADR-0016)
//
// Every session.start must declare consent_mode, one of three values, with no
// default that grants capability (mirroring ADR-0011 decision 3's own "an
// unconfigured invocation is exactly as safe as before" posture):
//
//   - "remote_interactive" — every permission-requiring decision bubbles live
//     to this client, per action, over a new server-to-client consent.request
//     (below). Nothing is declared ahead of time; the client answers each one
//     as it arrives.
//   - "unattended_policy" — ADR-0011's existing declared allowlist
//     (--policy-file) answers instead, exactly as before this ADR, but the
//     session.start call must also carry containment_provided: true — an
//     explicit acknowledgment that the caller is supplying real
//     process/container containment (ADR-0011 decision 4 is unchanged: this
//     package never does that itself). Omitting consent_mode entirely, or
//     requesting "unattended_policy" without the acknowledgment, is a startup
//     usage error, refused before engine.Open runs.
//   - "auto" (ADR-0017) — the harness answers itself, from a fixed rule: a shell
//     command whose directory is inside the session root, and which matches
//     nothing on a built-in never-allow list (sudo, rm outside the root, a
//     forced git push, a download piped into a shell, a redirection outside the
//     root), is allowed without a consent.request; a match is refused with a
//     reason, and so is every write outside the root. The list is not a sandbox
//     and cannot be shortened; session.start may add to it with never_allow.
//     Every decision is journalled as source "auto".
//
// --ask-policy-file (KAN-1028) is untouched by this and stays process-level:
// ADR-0016 only reopens the Consenter/permission half of consent, not the ask
// tool's.
//
// # consent.request: the one server-initiated request on this wire
//
// Every other message from server to client is a notification (session.event)
// or a response to something the client asked. consent.request is the
// exception: the server mints its own id, sends a request, and blocks the
// turn until a matching reply arrives or a bounded timeout elapses (ADR-0016
// decision 5), denying on either a timeout or a malformed/refused reply —
// never treated as though granted.
//
//	--> {"jsonrpc":"2.0","id":"c-1","method":"consent.request","params":{"session":"s1","kind":"run_shell","tool":"run_shell","detail":"uv run pytest -v","reason":"remote_interactive","resolved":""}}
//	<-- {"jsonrpc":"2.0","id":"c-1","result":{"answer":"allow"}}
//
// result.answer is one of "allow", "allow_session", "deny" —
// engine.ConsentAnswer's three values, spelled out the way every other enum on
// this wire is (decision, source, stop). Every resulting
// journal.PermissionDecided is stamped permission.SourceRemote, never
// SourceUser or SourcePolicy: kopicode cannot verify who or what answered on
// the far end of the channel.

// jsonrpcVersion is the only "jsonrpc" value this surface accepts or emits.
const jsonrpcVersion = "2.0"

// The methods a client calls, the one notification the server sends back, and
// the one request the server itself initiates (ADR-0016).
const (
	methodSessionStart   = "session.start"
	methodSessionSubmit  = "session.submit"
	methodSessionCancel  = "session.cancel"
	methodSessionClose   = "session.close"
	methodSessionUsage   = "session.usage"
	methodSessionHandoff = "session.handoff"
	methodServerSessions = "server.sessions" // the session table, ADR-0030
	methodSessionEvents  = "session.events"  // journal replay after a seq, ADR-0030
	methodServerShutdown = "server.shutdown" // close every session and end the process, ADR-0030
	methodServerHello    = "server.hello"    // capabilities, see capabilities.go
	methodAskRequest     = "ask.request"     // server → client request (ADR-0020)
	methodSessionEvent   = "session.event"   // server → client notification
	methodConsentRequest = "consent.request" // server → client request
)

// The consent_mode values session.start accepts (ADR-0016 decision 3, ADR-0017).
// There is no "default" value: consent_mode is required, and a missing or
// unrecognised one is a usage error, not a fallback.
const (
	consentModeRemoteInteractive = sessioncore.ConsentRemoteInteractive
	consentModeUnattendedPolicy  = sessioncore.ConsentUnattendedPolicy
	consentModeAuto              = sessioncore.ConsentAuto
)

// JSON-RPC error codes. The first four are the spec's reserved values; the
// server-defined ones sit in the reserved -32000..-32099 range and name the
// failures particular to this surface, so a client can branch on the code
// rather than parse the message.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603 // a session could not be closed cleanly

	codeUnknownSession = -32000 // session.submit/cancel named an id with no open session
	codeSessionExists  = -32001 // session.start named an id already open in this process
	codeOpenFailed     = -32002 // engine.Open refused: a bad model, a missing credential
	codeUsageError     = -32003 // the arm could not be resolved (an unknown model or harness)
	// -32004 is retired: it was codeSessionBusy, a submit while a turn was in
	// flight, which KAN-1030 replaced with a per-session queue that never rejects.
	codeSessionLocked = -32005 // session.start's dir is already held by another live session (internal/lock)
)

// rpcRequest is one client-to-server line. Params stays raw so each method
// decodes its own shape and a params error is that method's to report.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`

	// conn is the connection the request arrived on, and where its response goes.
	// A request's id belongs to its own client, so a response is never sent to a
	// client that replaced it (ADR-0030 decision 2).
	conn *conn
}

// rpcLine is every field an inbound line might carry, decoded once so
// handleLine can tell which of two shapes it is before committing to either: a
// client-to-server request (Method set, Result/Error absent) or a client's
// reply to a server-initiated consent.request (Result or Error set, Method
// absent — ADR-0016). Every rpcRequest field name and tag matches this
// struct's, so a request line converts to one with a plain field copy.
type rpcLine struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcResponse answers one request. Exactly one of Result and Error is set; the
// id is echoed verbatim from the request so the client can match it.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcNotification is a server → client message with no id and no reply.
type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// rpcRequestOut is a server → client request: the mirror of rpcRequest, for
// the one shape a notification (no id, no reply expected) cannot carry.
// consent.request (ADR-0016) is the only user of this today. The id is minted
// by the server rather than echoed, which is why this is a distinct type
// rather than rpcRequest reused.
type rpcRequestOut struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  any             `json:"params"`
}

// startParams, submitParams and cancelParams are the three methods' inputs.
type startParams struct {
	Session string `json:"session"`
	Dir     string `json:"dir"`
	Prompt  string `json:"prompt"`
	Model   string `json:"model"`
	Harness string `json:"harness"`
	// HarnessConfig is a path to a declared harness-config file (ADR-0010), the
	// same axis Harness chooses; a relative path resolves against Dir. Naming
	// both is a usage error, decided in engine.ResolveSelection.
	HarnessConfig string `json:"harness_config"`

	// MaxTurns caps the turns one prompt may take, and TokenBudget the tokens
	// the whole session may spend (0 is unbounded); both override the harness
	// default for this session and move its config hash (ADR-0022).
	MaxTurns    *int `json:"max_turns"`
	TokenBudget *int `json:"token_budget"`

	// ConsentMode is ADR-0016 decision 3's required declaration:
	// consentModeRemoteInteractive, consentModeUnattendedPolicy or
	// consentModeAuto (ADR-0017). There is no
	// default — omitting it, or naming anything else, is a startup usage error
	// (codeUsageError), refused before engine.Open runs. See buildConsentOptions.
	ConsentMode string `json:"consent_mode"`

	// ContainmentProvided is required, and must be true, when ConsentMode is
	// consentModeUnattendedPolicy: the caller's explicit acknowledgment that it
	// is supplying real process/container containment for this session
	// (ADR-0011 decision 4 — this package never does that itself). Ignored
	// when ConsentMode is consentModeRemoteInteractive, which carries no
	// equivalent requirement.
	ContainmentProvided bool `json:"containment_provided"`

	// NeverAllow adds entries ("command [token ...]") to consentModeAuto's
	// built-in never-allow list; it cannot remove or narrow one. Supplying it
	// under any other consent_mode is a usage error: nothing would consult it,
	// and a caller who sent a never-allow list is relying on it.
	NeverAllow []string `json:"never_allow"`

	// ConsentTimeout overrides --consent-timeout for this session: a Go
	// duration string such as "5m", within the same bounds as the flag. Only
	// consent_mode "remote_interactive" waits on a live answer, so sending it
	// under any other mode is a usage error.
	ConsentTimeout string `json:"consent_timeout"`

	// ReadOnly refuses every file write for this session (ADR-0019). A usage
	// error under consent_mode "auto". Shell is not made read-only.
	ReadOnly bool `json:"read_only"`

	// PlanMode starts the session in plan mode (KOP-258): file writes, shell and MCP
	// calls are refused by the gate in every consent mode, including auto. It ends
	// with a new session; there is no method to leave it.
	PlanMode bool `json:"plan_mode"`

	// ProtectedPaths are paths inside dir the session may not change
	// (ADR-0037): a file write under one is refused in every consent mode, and
	// under auto and unattended_policy a shell line whose write target the
	// tokenizer can see is under one is refused too. Not a sandbox: a build step
	// or an interpreter that writes the tree is not seen. Feature
	// session.protected_paths.
	ProtectedPaths []string `json:"protected_paths"`

	// AskMode is "" or "remote" (ADR-0020): "remote" puts the model's ask to the
	// client as an ask.request instead of the process ask policy or the fixed
	// refusal. Needs consent_mode "remote_interactive".
	AskMode string `json:"ask_mode"`

	// Handoff is a handoff document, as session.handoff returned it, to start
	// from (ADR-0026): the session is told it once, as its first message, and
	// starts with verification not run. HandoffFrom names the session it came
	// from, for the record.
	Handoff     string `json:"handoff"`
	HandoffFrom string `json:"handoff_from"`

	// Resume is the id of an earlier session to continue on the same working
	// tree, as `kopicode sessions` and session_started carry it. Session stays
	// the client's own key and may differ. An id with no record is a usage error.
	Resume string `json:"resume"`
}

type submitParams struct {
	Session string `json:"session"`
	Prompt  string `json:"prompt"`
}

type cancelParams struct {
	Session string `json:"session"`
}

// handoffParams / handoffResult are session.handoff's shapes. Document is the
// whole text, the model's sections and the facts block kopicode wrote from the
// journal; Path is where it was written on the server's disk.
type handoffParams struct {
	Session string `json:"session"`
	Goal    string `json:"goal"`
}

type handoffResult struct {
	Session  string `json:"session"`
	Goal     string `json:"goal,omitempty"`
	Document string `json:"document"`
	Path     string `json:"path"`
}

// turnResult is what session.start and session.submit return: the stop the turn
// settled on, projected the same way `run --print`'s last line is, so a serve
// client and a --print consumer read an outcome identically. Record is set only
// by start, the one call that opened the journal.
type turnResult struct {
	Session  string `json:"session"`
	Record   string `json:"record,omitempty"`
	Stop     string `json:"stop"`
	ExitCode int    `json:"exit_code"`
	Turns    int    `json:"turns"`
	// Usage is the session's usage as the turn settled (feature usage.context
	// and its siblings); see usageSummary.
	Usage *usageSummary `json:"usage,omitempty"`
	// Instructions is the AGENTS.md files the session found, on start only
	// (feature session.instructions, ADR-0032).
	Instructions []instructionSummary `json:"instructions,omitempty"`
}

// instructionSummary is one AGENTS.md in a session.start result: where it was,
// how big, and whether the model was shown it (false when the byte cap dropped
// it). Shared by serve and mcp so the two report the same list.
type instructionSummary struct {
	Path   string `json:"path"`
	Bytes  int    `json:"bytes"`
	Loaded bool   `json:"loaded"`
}

func instructionSummariesOf(files []engine.InstructionFile) []instructionSummary {
	var out []instructionSummary
	for _, f := range files {
		out = append(out, instructionSummary{Path: f.Path, Bytes: f.Bytes, Loaded: f.Loaded})
	}
	return out
}

// usageParams / usageResult are session.usage's shapes: a pull for a session's
// usage now, answerable while a turn is running.
type usageParams struct {
	Session string `json:"session"`
}

type usageResult struct {
	Session string        `json:"session"`
	Usage   *usageSummary `json:"usage"`
}

// cancelResult acknowledges a cancel. The cancelled turn reports its own
// StopCancelled through start/submit's own response; this only says the signal
// was delivered.
type cancelResult struct {
	Session   string `json:"session"`
	Cancelled bool   `json:"cancelled"`
}

// closeParams / closeResult are session.close's shapes. The result says the
// session is gone; why it ended is on its session_ended event, announced before
// this response.
type closeParams struct {
	Session string `json:"session"`
}

type closeResult struct {
	Session string `json:"session"`
	Closed  bool   `json:"closed"`
}

// eventParams wraps one journal-derived event as a notification's params,
// tagged with the session it belongs to (ADR-0013 decision 3: Options.Events
// tees as notifications carrying the session id). The event itself is the exact
// `record` projection `run --print` emits, so the two surfaces speak one event
// vocabulary.
type eventParams struct {
	Session string `json:"session"`
	Event   record `json:"event"`
}

// serveCmd is `kopicode serve`. It parses the process-level flags, builds the
// base options every session inherits, and hands the run loop the process's own
// stdio.
func serveCmd(args []string, stdout, stderr io.Writer) int {
	var listen string
	var idle time.Duration
	base, timeout, code, ok := residentOptions("serve", "a task arrives over the wire as session.start's prompt, "+
		"not on the command line", args, stderr, func(fs *flag.FlagSet) {
		fs.StringVar(&listen, "listen", "", "listen on this unix socket (mode 0600) instead of stdio: the process "+
			"and its sessions outlive a client, and a new connection replaces the one before it (ADR-0030)")
		fs.DurationVar(&idle, "idle-timeout", defaultIdleTimeout, "with --listen: exit after this long with no client "+
			"connected and no open session, for example 30m; 0 never exits on idleness")
	})
	if !ok {
		return code
	}
	if idle < 0 {
		say(stderr, "kopicode: serve --idle-timeout cannot be negative (0 disables it)\n")
		return exitUsage
	}
	if listen != "" {
		// A signal is the way a supervisor ends a process it cannot close stdin of.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serveListen(ctx, listen, stderr, base, timeout, idle)
	}
	return serveWith(context.Background(), os.Stdin, stdout, stderr, base, timeout)
}

// residentOptions parses the process-level flags the two resident front ends
// (`serve` and `mcp`) share and builds the base options every session inherits.
// ok is false when the process should exit with code instead of running.
func residentOptions(name, noArgsHint string, args []string, stderr io.Writer, extra ...func(*flag.FlagSet)) (base engine.Options, consentTimeout time.Duration, code int, ok bool) {
	fs := flag.NewFlagSet("kopicode "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	debug := fs.Bool("debug", false, "engine diagnostics on stderr")
	// Reused verbatim from `run --print` (ADR-0011 decision 5 / ADR-0013
	// decision 5): a declared allowlist answering shell/write consent, or the
	// refuse-everything default when unset.
	policyFile := fs.String("policy-file", "", "load a declared-allowlist policy file (ADR-0011) governing "+
		"shell/write consent for every unattended_policy session; unset means refuse everything")
	// ADR-0013 decision 6 / KAN-1028: the orchestrator's standing answer for an
	// ask call nobody can answer, or the fixed headless refusal when unset.
	askPolicyFile := fs.String("ask-policy-file", "", "load an ask-policy file (ADR-0013) whose note answers "+
		"the model's ask calls for every session; unset means the fixed 'no human is present' refusal")
	// ADR-0027: every session this process opens talks to this endpoint instead
	// of OpenRouter. Each session.start must then name a model the endpoint serves.
	providerURL := fs.String("provider-url", "", "send every session's requests to this OpenAI-compatible endpoint "+
		"instead of OpenRouter (unpinned, never a benchmark arm; the key is KOPICODE_PROVIDER_API_KEY, optional on loopback)")
	// ADR-0035 decision 4: the Codex provider uses one person's ChatGPT login and
	// is for their own development use. A resident process serves sessions for
	// someone else (cuttlefish is the case), so the flag is refused here, and the
	// user file's `provider` key is never read by serve or mcp.
	fs.Func("provider", "not available on serve or mcp (the codex and anthropic providers are for your own interactive use, ADR-0035, ADR-0049)", func(string) error {
		return errors.New("--provider is not available on `" + name + "`: the codex provider uses one person's ChatGPT login " +
			"(ADR-0035 decision 4) and the anthropic provider is not offered on the resident surfaces yet (ADR-0049)")
	})
	timeoutFlag := fs.Duration("consent-timeout", remoteConsentTimeout, "how long a live consent request "+
		"(consent_mode remote_interactive) waits for the client's answer before it is denied, for example 5m; "+
		"between 1s and 24h")
	for _, add := range extra {
		add(fs)
	}
	if err := fs.Parse(args); err != nil {
		// flag has already printed the error and the usage. A help request is not
		// an error: -h/--help exits 0, everything else is a usage error.
		if errors.Is(err, flag.ErrHelp) {
			return base, 0, exitSuccess, false
		}
		return base, 0, exitUsage, false
	}
	setupLogging(*debug, stderr)

	if fs.NArg() != 0 {
		say(stderr, "kopicode: `%s` takes no positional arguments; %s\n", name, noArgsHint)
		return base, 0, exitUsage, false
	}
	consentTimeout, err := parseConsentTimeout(*timeoutFlag)
	if err != nil {
		say(stderr, "kopicode: %v\n", err)
		return base, 0, exitUsage, false
	}

	if *providerURL != "" {
		u, err := engine.ValidateProviderURL(*providerURL)
		if err != nil {
			say(stderr, "kopicode: %v\n", err)
			return base, 0, exitUsage, false
		}
		base.ProviderURL = u
	}

	// Loaded up front, the same ordering ADR-0007 decision 4 holds every other
	// surface to: a malformed policy file is the caller's own mistake, refused
	// before any session is opened or any request is read.
	if *policyFile != "" {
		pf, err := engine.LoadPolicyFile(*policyFile)
		if err != nil {
			say(stderr, "kopicode: %v\n", err)
			return base, 0, exitUsage, false
		}
		base.Policy = &pf
	}
	if *askPolicyFile != "" {
		ap, err := engine.LoadAskPolicyFile(*askPolicyFile)
		if err != nil {
			say(stderr, "kopicode: %v\n", err)
			return base, 0, exitUsage, false
		}
		base.AskPolicy = &ap
	}
	return base, consentTimeout, exitSuccess, true
}

// serveWith is the run loop, taking its streams and base options in the open so a
// test can drive scripted JSON-RPC lines through an in-memory reader and point
// base.ProviderBaseURL at an httptest server — the same seam print_test.go uses
// for `run --print`.
//
// base carries what every session inherits (Policy, AskPolicy, ProviderBaseURL);
// Dir and Selection are per-session, resolved from each session.start.
// consentTimeout bounds every live consent request (`--consent-timeout`).
func serveWith(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, base engine.Options, consentTimeout time.Duration) int {
	s := newServer(ctx, stderr, base, consentTimeout)
	c := newConn(stdout, nil)
	// Stdout is the one connection there is, and a failed write to it is reported.
	c.report = func(err error) { say(stderr, "kopicode: writing the serve output: %v\n", err) }
	s.attach(c)
	return s.run(stdin, c)
}

// newServer builds the server around its session manager.
func newServer(ctx context.Context, stderr io.Writer, base engine.Options, consentTimeout time.Duration) *server {
	s := &server{stderr: stderr, consentTimeout: consentTimeout, shutdown: make(chan struct{})}
	// The Manager is the session lifecycle both resident front ends share
	// (ADR-0015 decision 3); this file is only the JSON-RPC skin over it.
	s.mgr = sessioncore.New(ctx, base, stderr, func(id string, timeout time.Duration) engine.Consenter {
		return newRemoteConsenter(s, id, timeout).Ask
	})
	s.mgr.SetRemoteAsk(func(id string, timeout time.Duration) engine.Answerer {
		return newRemoteAsker(s, id, timeout).Ask
	})
	return s
}

// server is the JSON-RPC skin: it frames the wire and maps sessioncore.Manager's
// outcomes onto it. The sessions themselves live in the Manager.
type server struct {
	mgr    *sessioncore.Manager
	stderr io.Writer

	// consentTimeout bounds every live consent request (--consent-timeout).
	consentTimeout time.Duration

	// cur is the connection notifications and server-initiated requests go to:
	// stdout for the life of a stdio process, the latest client on a socket
	// (--listen), nil while a socket has none. sent holds each consent.request
	// and ask.request still waiting for an answer, so a client that replaces
	// the one that was asked is asked again. connMu guards both, and is held
	// across the write of a request so a replacement cannot see it half-sent.
	connMu sync.Mutex
	cur    *conn
	sent   map[string]rpcRequestOut

	// shutdown is closed, once, when the process has been asked to end: by
	// server.shutdown or by the idle timeout (see requestShutdown).
	shutdown     chan struct{}
	shutdownOnce sync.Once

	// consentMu, consentSeq and pending back every remoteConsenter's blocking
	// round trip (ADR-0016, see serve_consent.go). Deliberately its own lock: a
	// consent wait has nothing to do with session bookkeeping, and a turn
	// blocked on a remote answer must not contend with the read loop
	// dispatching session.cancel for an unrelated session.
	consentMu  sync.Mutex
	consentSeq int64
	pending    map[string]chan consentReply
}

// run reads one JSON message per line until stdin closes, dispatching each, then
// shuts every open session down. A line that will not parse gets a parse-error
// response and the loop continues — one bad message does not end the process.
func (s *server) run(stdin io.Reader, c *conn) int {
	// Reading stdin cannot be interrupted, so a server.shutdown is waited for
	// beside it: the process is about to exit and takes the reader with it.
	done := make(chan struct{})
	go func() {
		s.readLines(stdin, c)
		close(done)
	}()
	select {
	case <-done:
	case <-s.shutdown:
	}
	s.mgr.Shutdown()
	return exitSuccess
}

// readLines dispatches each line of r, which arrived on c, until r ends. It does
// not end the sessions: a stdio process does that when its one client goes, and a
// socket process keeps them for the next client.
func (s *server) readLines(r io.Reader, c *conn) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			s.handleLine(c, trimmed)
		}
		if err != nil {
			if err != io.EOF && !c.isClosed() {
				say(s.stderr, "kopicode: reading the serve input: %v\n", err)
			}
			return
		}
	}
}

// handleLine parses and dispatches one message. A request with an id gets
// exactly one response; a parse failure or an unknown method is reported against
// whatever id could be recovered (null when even that failed).
//
// A method-less line is one of two things, not one: the ordinary malformed
// case (nothing on this wire sends such a line deliberately), or a client's
// reply to a server-initiated consent.request (ADR-0016) — which carries a
// result or an error but never a method, the same shape JSON-RPC gives every
// response. deliverReply tries the second reading first; only a line that is
// neither a request nor a recognisable reply falls through to the original
// refusal.
func (s *server) handleLine(c *conn, line string) {
	var raw rpcLine
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		s.writeError(rpcRequest{conn: c}, codeParseError, fmt.Sprintf("not valid JSON: %v", err))
		return
	}
	if raw.Method == "" {
		if raw.Result != nil || raw.Error != nil {
			// A well-formed reply, whether or not anything is still waiting
			// for it — a late answer after a timeout or a cancelled turn has
			// nothing to deliver to and is dropped silently rather than
			// reported as malformed, since the message itself was never
			// wrong.
			s.deliverConsentReply(raw)
			return
		}
		s.writeError(rpcRequest{ID: raw.ID, conn: c}, codeInvalidRequest, "request has no method")
		return
	}
	req := rpcRequest{JSONRPC: raw.JSONRPC, ID: raw.ID, Method: raw.Method, Params: raw.Params, conn: c}

	switch req.Method {
	case methodSessionStart:
		s.dispatchStart(req)
	case methodSessionSubmit:
		s.dispatchSubmit(req)
	case methodSessionCancel:
		s.handleCancel(req)
	case methodSessionClose:
		s.dispatchClose(req)
	case methodSessionUsage:
		s.handleUsage(req)
	case methodSessionHandoff:
		s.dispatchHandoff(req)
	case methodServerSessions:
		s.handleSessions(req)
	case methodSessionEvents:
		s.handleEvents(req)
	case methodServerShutdown:
		s.handleShutdown(req)
	case methodServerHello:
		s.writeResult(req, currentCapabilities())
	default:
		s.writeError(req, codeMethodNotFound, fmt.Sprintf("unknown method %q; this surface has "+
			"session.start, session.submit, session.cancel, session.handoff, session.close, session.usage, "+
			"session.events, server.sessions, server.shutdown and server.hello", req.Method))
	}
}

// rpcErrorFor maps a sessioncore.Manager refusal onto this wire's error codes.
func rpcErrorFor(e *sessioncore.Error) (int, string) {
	switch e.Kind {
	case sessioncore.KindUsage:
		return codeUsageError, e.Message
	case sessioncore.KindUnknownSession:
		return codeUnknownSession, e.Message
	case sessioncore.KindSessionExists:
		return codeSessionExists, e.Message
	case sessioncore.KindSessionLocked:
		return codeSessionLocked, e.Message
	case sessioncore.KindInternal:
		return codeInternalError, e.Message
	default:
		return codeOpenFailed, e.Message
	}
}

func (s *server) writeSessionError(to rpcRequest, e *sessioncore.Error) {
	code, msg := rpcErrorFor(e)
	s.writeError(to, code, msg)
}

func turnResultOf(r sessioncore.TurnResult) turnResult {
	return turnResult{Session: r.Session, Record: r.Record, Stop: r.Stop, ExitCode: r.ExitCode, Turns: r.Turns,
		Usage: usageSummaryOf(r.Usage), Instructions: instructionSummariesOf(r.Instructions)}
}

// dispatchStart opens a session and queues its first turn, on the read-loop
// goroutine. The response is written by the session's worker when the opening
// turn settles.
func (s *server) dispatchStart(req rpcRequest) {
	var p startParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.start params: %v", err))
		return
	}
	switch {
	case p.Session == "":
		s.writeError(req, codeInvalidParams, "session.start needs a session id to key the session by")
		return
	case p.Dir == "":
		s.writeError(req, codeInvalidParams, "session.start needs a dir: the working tree to run in")
		return
	case p.Prompt == "":
		s.writeError(req, codeInvalidParams, "session.start needs a prompt: the first turn's task")
		return
	}

	var timeout time.Duration
	if p.ConsentTimeout != "" {
		d, err := time.ParseDuration(p.ConsentTimeout)
		if err == nil {
			d, err = parseConsentTimeout(d)
		}
		if err != nil {
			s.writeError(req, codeUsageError, fmt.Sprintf("session.start consent_timeout %q: %v", p.ConsentTimeout, err))
			return
		}
		timeout = d
	}

	// StartAsync: engine.Open runs on the session's worker, not on this read
	// loop, so cancel, sessions and other starts are answered meanwhile (KAN-2015).
	// A submit for this id that follows queues behind the open, in order.
	id := req
	if err := s.mgr.StartAsync(sessioncore.StartParams{
		ID: p.Session, Dir: p.Dir, Prompt: p.Prompt,
		Model: p.Model, Harness: p.Harness, HarnessConfig: p.HarnessConfig,
		MaxTurns: p.MaxTurns, TokenBudget: p.TokenBudget,
		ConsentMode: p.ConsentMode, ContainmentProvided: p.ContainmentProvided, NeverAllow: p.NeverAllow,
		ConsentTimeout: timeout, ReadOnly: p.ReadOnly, PlanMode: p.PlanMode, ProtectedPaths: p.ProtectedPaths, AskMode: p.AskMode,
		Handoff: p.Handoff, ParentSession: p.HandoffFrom, Resume: p.Resume,
	}, s.notifier(p.Session), sessioncore.Turn{Done: func(r sessioncore.TurnResult) {
		s.writeResult(id, turnResultOf(r))
	}, Fail: func(e *sessioncore.Error) {
		s.writeSessionError(id, e)
	}}); err != nil {
		s.writeSessionError(req, err)
	}
}

// dispatchSubmit queues the next turn on an already-open session. It never runs
// the turn itself and never rejects a busy session.
func (s *server) dispatchSubmit(req rpcRequest) {
	var p submitParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.submit params: %v", err))
		return
	}
	if p.Session == "" {
		s.writeError(req, codeInvalidParams, "session.submit needs a session id")
		return
	}
	if p.Prompt == "" {
		s.writeError(req, codeInvalidParams, "session.submit needs a prompt: the next turn's task")
		return
	}
	id := req
	if err := s.mgr.Submit(p.Session, p.Prompt, sessioncore.Turn{Done: func(r sessioncore.TurnResult) {
		s.writeResult(id, turnResultOf(r))
	}, Fail: func(e *sessioncore.Error) {
		s.writeSessionError(id, e) // the session it queued on never opened
	}}); err != nil {
		s.writeSessionError(req, err)
	}
}

// dispatchHandoff queues a handoff draft behind the turns a session has already
// accepted and answers when the document is ready. Like submit it never waits on
// the read loop.
func (s *server) dispatchHandoff(req rpcRequest) {
	var p handoffParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.handoff params: %v", err))
		return
	}
	if p.Session == "" {
		s.writeError(req, codeInvalidParams, "session.handoff needs a session id")
		return
	}
	id := req
	if err := s.mgr.Handoff(p.Session, p.Goal, func(r sessioncore.HandoffResult, e *sessioncore.Error) {
		if e != nil {
			s.writeSessionError(id, e)
			return
		}
		s.writeResult(id, handoffResult{Session: r.Session, Goal: r.Goal, Document: r.Document, Path: r.Path})
	}); err != nil {
		s.writeSessionError(req, err)
	}
}

// dispatchClose queues the end of a session behind the turns it has already
// accepted. It never waits, so a slow turn ahead of it cannot stall the loop
// that session.cancel needs.
func (s *server) dispatchClose(req rpcRequest) {
	var p closeParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.close params: %v", err))
		return
	}
	if p.Session == "" {
		s.writeError(req, codeInvalidParams, "session.close needs a session id")
		return
	}
	id := req
	if err := s.mgr.Close(p.Session, func(e *sessioncore.Error) {
		if e != nil {
			s.writeSessionError(id, e)
			return
		}
		s.writeResult(id, closeResult{Session: p.Session, Closed: true})
	}); err != nil {
		s.writeSessionError(req, err)
	}
}

// handleUsage answers session.usage inline on the read loop, like cancel: it
// reads a snapshot and never queues behind the turn it is asking about.
func (s *server) handleUsage(req rpcRequest) {
	var p usageParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.usage params: %v", err))
		return
	}
	if p.Session == "" {
		s.writeError(req, codeInvalidParams, "session.usage needs a session id")
		return
	}
	u, err := s.mgr.Usage(p.Session)
	if err != nil {
		s.writeSessionError(req, err)
		return
	}
	s.writeResult(req, usageResult{Session: p.Session, Usage: usageSummaryOf(u)})
}

// handleCancel cancels a session's in-flight turn. It runs inline on the read
// loop so a cancel reaches the turn it targets while that turn is still running,
// never queued behind it.
func (s *server) handleCancel(req rpcRequest) {
	var p cancelParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req, codeInvalidParams, fmt.Sprintf("session.cancel params: %v", err))
		return
	}
	if p.Session == "" {
		s.writeError(req, codeInvalidParams, "session.cancel needs a session id")
		return
	}
	if err := s.mgr.Cancel(p.Session); err != nil {
		s.writeSessionError(req, err)
		return
	}
	s.writeResult(req, cancelResult{Session: p.Session, Cancelled: true})
}

// --- writing the wire -------------------------------------------------------

// notifier is the engine.Observer a session announces its record through: every
// non-delta event becomes a session.event notification tagged with the session
// id. Deltas are dropped for print.go's reason — they are not in the record, and
// this stream carries only what the record holds.
func (s *server) notifier(session string) engine.Observer {
	return func(ev engine.Event) {
		if ev.Kind == engine.EventDelta {
			return
		}
		s.write(rpcNotification{
			JSONRPC: jsonrpcVersion,
			Method:  methodSessionEvent,
			Params:  eventParams{Session: session, Event: recordOf(ev)},
		})
	}
}

func (s *server) writeResult(to rpcRequest, result any) {
	s.reply(to).write(rpcResponse{JSONRPC: jsonrpcVersion, ID: idOrNull(to.ID), Result: result})
}

func (s *server) writeError(to rpcRequest, code int, message string) {
	s.reply(to).write(rpcResponse{JSONRPC: jsonrpcVersion, ID: idOrNull(to.ID), Error: &rpcError{Code: code, Message: message}})
}

// reply is where a response to to goes: the connection the request arrived on,
// whether or not it is still the current one. Its id means something only to that
// client, so a response to a client that has been replaced is dropped, never sent
// to its successor. A request built without a connection (a test's) answers on
// the current one.
func (s *server) reply(to rpcRequest) *conn {
	if to.conn != nil {
		return to.conn
	}
	return s.current()
}

// write sends a notification to the current client, or drops it when there is
// none: what a client misses while away it reads back with session.events.
func (s *server) write(v any) {
	s.current().write(v)
}

func (s *server) current() *conn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.cur
}

// sendRequest sends a consent.request or ask.request under id to the current
// client and remembers it until forgotten, so a client that arrives later is
// asked as well.
func (s *server) sendRequest(id string, msg rpcRequestOut) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.sent == nil {
		s.sent = map[string]rpcRequestOut{}
	}
	s.sent[id] = msg
	s.cur.write(msg)
}

// forgetRequest drops a request that has been answered, has timed out or whose
// turn ended.
func (s *server) forgetRequest(id string) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	delete(s.sent, id)
}

// attach makes c the connection the server talks to and sends it every request
// still waiting for an answer, in the order they were asked. The caller has
// already closed the connection it replaces.
func (s *server) attach(c *conn) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.cur = c
	ids := make([]string, 0, len(s.sent))
	for id := range s.sent {
		ids = append(ids, id)
	}
	// "c-<n>" with n counting up: order by length, then text, is order by n.
	slices.SortFunc(ids, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	for _, id := range ids {
		c.write(s.sent[id])
	}
}

// conn is one client connection: an encoder over its stream, and the way to end
// it. A nil *conn is a connection that is not there, and every method on it is a
// no-op, which is what a socket server with no client writes to.
type conn struct {
	mu     sync.Mutex // serialises writes
	enc    *json.Encoder
	raw    io.Closer   // the stream to close on replacement; nil for stdio
	closed atomic.Bool // atomic because close must not wait for a write that is stuck
	// report is told of a failed write. Nil means the failure is the client
	// leaving: the connection is closed and nothing is said.
	report func(error)
}

func newConn(w io.Writer, raw io.Closer) *conn {
	enc := json.NewEncoder(w)
	// Off, for the reason journal.Marshal and print.go's emitter both give: the
	// default rewrites <, > and & as \uXXXX, so a diff or tool output would read
	// as different bytes on this stream than in the record it came from.
	enc.SetEscapeHTML(false)
	return &conn{enc: enc, raw: raw}
}

// write encodes one value as a line under the connection's lock, so the
// notifications off a turn's goroutine and the responses off the read loop never
// interleave. A write failure on stdout is reported once per attempt to stderr;
// there is nowhere else to put it, and a resident process whose client vanished
// has nothing left to say to it.
func (c *conn) write(v any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return
	}
	if err := c.enc.Encode(v); err != nil {
		if c.report != nil {
			c.report(err)
			return
		}
		c.close()
	}
}

// close ends the connection. A write blocked on a client that stopped reading
// fails at once, which is how a replacement gets past a stuck predecessor.
func (c *conn) close() {
	if c == nil {
		return
	}
	// Marked first, so the reader that fails because of this close knows it was
	// asked to, and done without the write lock, which a blocked write holds.
	c.closed.Store(true)
	if c.raw != nil {
		_ = c.raw.Close()
	}
}

func (c *conn) isClosed() bool { return c == nil || c.closed.Load() }

// idOrNull keeps a response's id a JSON null when the request had none, which is
// what JSON-RPC requires for an error that could not be tied to a request.
func idOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}
