// Package session is the protocol-independent core of the resident front ends
// (ADR-0015 decision 3): `kopicode serve`'s JSON-RPC wire and `kopicode mcp`'s
// MCP server are two skins over this one session lifecycle, so the two cannot
// drift into independently-maintained implementations of it.
//
// It owns what has nothing to do with message framing: the registry of open
// sessions, the FIFO queue and worker goroutine behind each one, start / submit
// / cancel / close against engine.Open, the consent-mode resolution that decides
// who answers a permission request, and shutdown. It does not own how an
// outcome reaches a client. Results come back through callbacks the skin
// supplies, and a session's events through the engine.Observer the skin hands
// in, so this package imports nothing but the engine (ADR-0003's import
// allowlist is untouched) and holds no transcript of its own: the journal is
// still the one record.
//
// Every turn of one session runs on that session's single worker, in order;
// different sessions' workers run concurrently. A submit while a turn is in
// flight waits its place rather than failing.
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leejianrong/kopicode/internal/engine"
)

// The consent_mode values a session may declare (ADR-0016 decision 3,
// ADR-0017). There is no default: the field is required, and a missing or
// unrecognised value is a usage error, not a fallback.
const (
	ConsentRemoteInteractive = "remote_interactive"
	ConsentUnattendedPolicy  = "unattended_policy"
	ConsentAuto              = "auto"
)

// Kind classifies an [Error] so a skin can map it onto its own vocabulary — a
// JSON-RPC error code, an MCP tool error — without parsing a message.
type Kind uint8

const (
	// KindUsage is the caller's own mistake: an unresolvable arm, a missing or
	// unrecognised consent_mode, a missing containment acknowledgment.
	KindUsage Kind = iota + 1
	// KindUnknownSession names an id with no open session.
	KindUnknownSession
	// KindSessionExists is a start for an id already open in this process.
	KindSessionExists
	// KindOpenFailed is engine.Open refusing: a bad model, a missing credential.
	KindOpenFailed
	// KindSessionLocked is a start whose working tree another live session holds.
	KindSessionLocked
	// KindInternal is a session that could not be closed cleanly.
	KindInternal
)

// Error is a refusal this package returns, carrying its [Kind].
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string { return e.Message }

func errf(k Kind, format string, args ...any) *Error {
	return &Error{Kind: k, Message: fmt.Sprintf(format, args...)}
}

// StartParams is what opening a session takes.
type StartParams struct {
	ID            string
	Dir           string
	Prompt        string
	Model         string
	Harness       string
	HarnessConfig string

	// MaxTurns and TokenBudget override the harness limits for this session
	// (ADR-0022). Nil MaxTurns / TokenBudget mean not given.
	MaxTurns    *int
	TokenBudget *int

	// ConsentMode is required — one of the Consent* constants.
	ConsentMode string

	// ContainmentProvided must be true under ConsentUnattendedPolicy (ADR-0011
	// decision 4).
	ContainmentProvided bool

	// NeverAllow adds entries to ConsentAuto's never-allow list (ADR-0017);
	// supplying it under any other mode is a usage error.
	NeverAllow []string

	// AskMode is "" (today's behaviour: the process ask policy, else the fixed
	// refusal) or AskModeRemote (ADR-0020): the model's ask is put to the
	// client live. Only meaningful under ConsentRemoteInteractive.
	AskMode string

	// ReadOnly refuses every file write for the session (ADR-0019). It is a
	// usage error under ConsentAuto, which would run shell unasked.
	ReadOnly bool

	// PlanMode starts the session in plan mode (KOP-258): the gate refuses file
	// writes, shell and MCP calls in every consent mode, and the model can read,
	// search and keep a todo list. Unlike ReadOnly it is allowed under ConsentAuto.
	PlanMode bool

	// ProtectedPaths are paths inside Dir the session may not change (ADR-0037):
	// the file tools refuse a write under one, in every consent mode, and the
	// shell policies refuse a line whose write target they can see is under one.
	ProtectedPaths []string

	// Handoff is a handoff document (ADR-0026) the session starts from, and
	// ParentSession the session it came from, recorded in the journal. Empty
	// means the session starts fresh.
	Handoff       string
	ParentSession string

	// Resume is the id of an earlier session (as `kopicode sessions` lists it)
	// whose history this one continues on the same working tree. It is the
	// journal id, and may differ from ID, the caller's key for the open
	// session. An id with no record is a [KindUsage] error, never a fresh
	// session. Empty starts a new one; it cannot be combined with Handoff.
	Resume string

	// ConsentTimeout overrides the process-wide live-consent timeout for this
	// session alone. Zero means "use the process default"; it is meaningful
	// only under ConsentRemoteInteractive, and the caller has already checked
	// its bounds.
	ConsentTimeout time.Duration
}

// Turn is a queued turn's callbacks. Begin, when set, is called from the
// session's worker immediately before the turn runs — a skin that routes events
// to whichever call is in flight uses it to learn which one that is. Done is
// called once, from the worker, when the turn settles. Fail is called instead of
// Done, from the worker, when the session never opened (see [Manager.StartAsync])
// and so the turn will not run. A nil Fail is ignored.
type Turn struct {
	Begin func()
	Done  func(TurnResult)
	Fail  func(*Error)
}

// HandoffResult is a drafted handoff (ADR-0026): the document, and the file it
// was projected to on the server's disk.
type HandoffResult struct {
	Session  string
	Goal     string
	Document string
	Path     string
}

// TurnResult is what a turn settled on, projected the way `run --print`'s last
// line is, so every surface reads an outcome identically. Record is set only on
// a session's opening turn, the one call that opened the journal.
type TurnResult struct {
	Session  string
	Record   string
	Stop     string
	ExitCode int
	Turns    int
	// Usage is the session's usage as the turn settled.
	Usage engine.Usage
	// Instructions is the AGENTS.md files the session found, set only on a
	// session's opening turn (ADR-0032).
	Instructions []engine.InstructionFile
}

// AskModeRemote is the one non-default StartParams.AskMode.
const AskModeRemote = "remote"

// RemoteAsk builds the live answerer for one session's ask tool (ADR-0020), with
// the same timeout meaning as [RemoteConsent]: zero is the process default.
type RemoteAsk func(sessionID string, timeout time.Duration) engine.Answerer

// RemoteConsent builds the live consenter for one session (ADR-0016), or is nil
// when the front end has no way to ask its peer — in which case a session
// declaring remote_interactive is refused rather than left to deny everything.
type RemoteConsent func(sessionID string, timeout time.Duration) engine.Consenter

// Manager is the resident state: the open sessions.
type Manager struct {
	ctx    context.Context
	base   engine.Options
	stderr io.Writer
	remote RemoteConsent
	// remoteAsk is nil for a front end with no live ask (kopicode mcp).
	remoteAsk RemoteAsk

	// mu guards the sessions map and every mutable field of a managed session —
	// its queue, its current-turn cancel handle and its closed flag — and backs
	// each session's cond. wg tracks the per-session worker goroutines so
	// Shutdown waits for them before closing anything.
	mu       sync.Mutex
	sessions map[string]*managed
	wg       sync.WaitGroup
	// ended keeps the last word on sessions that have ended, newest last and
	// bounded by endedKept, so a client that reconnects can still be told how a
	// session finished. A restarted id leaves it.
	ended []Info

	// now is the clock Sessions' last-event times are read from; a test sets it.
	now func() time.Time
}

// SetRemoteAsk gives the manager a live ask, called once after New and before
// any session starts.
func (m *Manager) SetRemoteAsk(f RemoteAsk) { m.remoteAsk = f }

// New builds a Manager. base carries what every session inherits (the declared
// policies, the provider base URL); Dir, Selection and the consent fields are
// per-session. remote may be nil.
func New(ctx context.Context, base engine.Options, stderr io.Writer, remote RemoteConsent) *Manager {
	return &Manager{ctx: ctx, base: base, stderr: stderr, remote: remote, sessions: map[string]*managed{}, now: time.Now}
}

// endedKept bounds how many ended sessions the Manager remembers.
const endedKept = 256

// managed is one open engine session and its queue of turns.
type managed struct {
	id   string
	dir  string
	sess *engine.Session

	// lastEvent is when the session last announced a recorded event, as Unix
	// nanoseconds; 0 until it has. It is written from the observer, which runs
	// inside the journal's append, so it is atomic rather than under mu.
	lastEvent atomic.Int64

	// busy, awaiting, pending and lastStop are what Sessions reports. All are
	// guarded by mu. busy is true while the worker runs a turn or a handoff;
	// awaiting and pending are set by a skin while it holds a question for the
	// client (see Awaiting).
	busy     bool
	awaiting State
	pending  string
	lastStop string

	// open is set while the session is registered but its engine session is not
	// yet open (StartAsync): the worker runs it before anything else, so every
	// request that arrives meanwhile queues behind it and keeps its order. It is
	// nil once sess is set. Guarded by mu.
	open func() (*engine.Session, error)

	cond    *sync.Cond
	queue   []job
	cancel  context.CancelFunc // the running turn's cancel, or nil between turns
	closed  bool               // shutdown asked this worker to drain and exit
	closing bool               // a Close is queued; no further turns are accepted
}

// job is one queued unit of work: a turn, or the end of the session.
type job struct {
	prompt    string
	isStart   bool
	turn      Turn
	isClose   bool
	closeDone func(*Error)

	// isHandoff is a handoff draft: one model call that leaves the session as
	// it was. It queues behind accepted turns because the engine runs one call
	// at a time, and session.cancel reaches it like a turn.
	isHandoff   bool
	goal        string
	handoffDone func(HandoffResult, *Error)
}

// Start opens a session and queues its first turn. engine.Open runs inline, on
// the caller, so the working-tree lock and its collision are decided before Start
// returns, and a failed Open leaves nothing behind: its id stays free to retry.
//
// events is the session's observer (nil announces nothing). turn's callbacks run
// from the session's worker. A non-nil *Error means nothing was opened and
// neither callback will be called. A front end that must keep answering other
// requests while sessions open uses [Manager.StartAsync].
func (m *Manager) Start(p StartParams, events engine.Observer, turn Turn) *Error {
	ms, open, rerr := m.prepareStart(p, events)
	if rerr != nil {
		return rerr
	}
	sess, err := open()
	if err != nil {
		m.unreserve(ms)
		return openError(err)
	}
	m.mu.Lock()
	ms.sess, ms.dir, ms.busy = sess, sess.Dir(), false
	ms.queue = []job{{prompt: p.Prompt, isStart: true, turn: turn}}
	m.ended = slices.DeleteFunc(m.ended, func(i Info) bool { return i.ID == p.ID })
	m.mu.Unlock()

	m.wg.Add(1)
	go m.worker(ms)
	return nil
}

// StartAsync is [Manager.Start] without the wait. Everything cheap and decidable
// from the request is still checked before it returns (a duplicate id, an
// unusable selection, a refused consent mode), and a non-nil *Error means nothing
// was registered. engine.Open itself, which is what costs tens of milliseconds (it
// shells out to git and takes the tree lock), runs on the session's own worker, so
// the caller's read loop is not held up and different sessions open concurrently.
//
// The session is registered, and reported by [Manager.Sessions] as running, before
// it is open. A Submit, Handoff or Close for the id that arrives meanwhile queues
// behind the open in order, which is the one ordering rule that matters: a submit
// sent straight after a start finds its session. If Open fails (the working tree
// is locked, say) the session is removed, its id is free again, and the Fail of
// the start turn and of every turn queued behind it is called with the error.
func (m *Manager) StartAsync(p StartParams, events engine.Observer, turn Turn) *Error {
	ms, open, rerr := m.prepareStart(p, events)
	if rerr != nil {
		return rerr
	}
	m.mu.Lock()
	ms.open, ms.dir = open, p.Dir
	ms.queue = []job{{prompt: p.Prompt, isStart: true, turn: turn}}
	m.mu.Unlock()

	m.wg.Add(1)
	go m.worker(ms)
	return nil
}

// prepareStart is the part of starting that is the same either way: reserve the
// id, resolve the selection and the consent options, and return the managed
// session with the func that opens its engine session. The reservation is what
// the old start lock protected: two starts for one id cannot both get past it.
func (m *Manager) prepareStart(p StartParams, events engine.Observer) (*managed, func() (*engine.Session, error), *Error) {
	ms := &managed{id: p.ID, busy: true} // a reserved session is not idle: it has a start to run
	ms.cond = sync.NewCond(&m.mu)
	m.mu.Lock()
	if _, exists := m.sessions[p.ID]; exists {
		m.mu.Unlock()
		return nil, nil, errf(KindSessionExists, "session %q is already open in this process", p.ID)
	}
	m.sessions[p.ID] = ms
	m.mu.Unlock()

	selection, err := engine.ResolveSelection(p.Dir, engine.SelectionOverrides{
		Model:         p.Model,
		Harness:       p.Harness,
		HarnessConfig: p.HarnessConfig,
		ProviderURL:   m.base.ProviderURL,
		MaxTurns:      p.MaxTurns,
		TokenBudget:   p.TokenBudget,
	})
	if err != nil {
		m.unreserve(ms)
		kind := KindOpenFailed
		if engine.IsSelectionUsageError(err) {
			kind = KindUsage
		}
		return nil, nil, &Error{Kind: kind, Message: err.Error()}
	}

	opts := m.base
	opts.Dir = p.Dir
	opts.SessionID = p.ID
	if p.Resume != "" {
		if p.Handoff != "" {
			m.unreserve(ms)
			return nil, nil, errf(KindUsage, "resume cannot be combined with handoff: a resumed session "+
				"already has its history, and a handoff starts a new one")
		}
		opts.SessionID, opts.Resume = p.Resume, true
	}
	opts.Selection = selection
	// Told once to a new session, as the REPL's are (ADR-0025, KOP-159); the
	// engine ignores it for a resumed or forked one.
	opts.Skills = engine.RepoSkills(p.Dir)
	opts.Events = func(ev engine.Event) {
		if ev.Kind != engine.EventDelta {
			ms.lastEvent.Store(m.now().UnixNano())
		}
		if events != nil {
			events(ev)
		}
	}
	opts.Handoff, opts.ParentSession = p.Handoff, p.ParentSession
	if rerr := m.buildConsentOptions(p, &opts); rerr != nil {
		m.unreserve(ms)
		return nil, nil, rerr
	}
	return ms, func() (*engine.Session, error) {
		sess, err := engine.Open(m.ctx, opts)
		if err != nil && opts.Resume && errors.Is(err, engine.ErrConfig) {
			// engine.Open's own text names an internal option; the caller's mistake
			// is an id that does not resolve (run --print says the same).
			return nil, &usageOpenError{fmt.Sprintf("no session %q to resume in this repository; "+
				"run `kopicode sessions` to see the ids you can resume from (%v)", p.Resume, err)}
		}
		return sess, err
	}, nil
}

// usageOpenError marks an engine.Open failure that is the caller's own mistake.
type usageOpenError struct{ msg string }

func (e *usageOpenError) Error() string { return e.msg }

// unreserve drops a session that never opened, freeing its id.
func (m *Manager) unreserve(ms *managed) {
	m.mu.Lock()
	if m.sessions[ms.id] == ms {
		delete(m.sessions, ms.id)
	}
	m.mu.Unlock()
}

func openError(err error) *Error {
	var ue *usageOpenError
	if errors.As(err, &ue) {
		return &Error{Kind: KindUsage, Message: ue.Error()}
	}
	kind := KindOpenFailed
	if errors.Is(err, engine.ErrSessionLocked) {
		kind = KindSessionLocked
	}
	return &Error{Kind: kind, Message: err.Error()}
}

// openFirst runs a StartAsync session's deferred engine.Open on its worker. It
// reports whether the session is now open. On failure the session leaves the map
// (so its id is reusable and a later request is told it is unknown), and every job
// queued behind the open is answered with the error rather than dropped.
func (m *Manager) openFirst(ms *managed) bool {
	m.mu.Lock()
	open := ms.open
	m.mu.Unlock()

	sess, err := open()

	m.mu.Lock()
	if err == nil {
		ms.sess, ms.dir, ms.open, ms.busy = sess, sess.Dir(), nil, false
		m.ended = slices.DeleteFunc(m.ended, func(i Info) bool { return i.ID == ms.id })
		m.mu.Unlock()
		return true
	}
	if m.sessions[ms.id] == ms {
		delete(m.sessions, ms.id)
	}
	ms.closed, ms.open, ms.busy = true, nil, false
	jobs := ms.queue
	ms.queue = nil
	m.mu.Unlock()

	oe := openError(err)
	for _, j := range jobs {
		switch {
		case j.isClose:
			j.closeDone(errf(KindUnknownSession, "session %q failed to open: %s", ms.id, oe.Message))
		case j.isHandoff:
			j.handoffDone(HandoffResult{}, oe)
		case j.turn.Fail != nil:
			j.turn.Fail(oe)
		}
	}
	return false
}

// Submit queues the next turn on an open session. It never runs the turn itself
// and never rejects a busy session. turn's callbacks run from the session's
// worker.
func (m *Manager) Submit(id, prompt string, turn Turn) *Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.sessions[id]
	if ms == nil {
		return errf(KindUnknownSession, "no open session %q; start one first", id)
	}
	if ms.closing {
		return errf(KindUnknownSession, "session %q is closing; start a new one", id)
	}
	ms.queue = append(ms.queue, job{prompt: prompt, turn: turn})
	ms.cond.Signal()
	return nil
}

// Handoff queues a handoff draft on an open session, behind the turns it has
// already accepted, and never waits: done is called from the session's worker
// with the document, or with an error. It does not end the session and does not
// change its conversation. A session that has run no turn yet answers with
// KindUsage, since there is nothing to hand off.
func (m *Manager) Handoff(id, goal string, done func(HandoffResult, *Error)) *Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.sessions[id]
	if ms == nil {
		return errf(KindUnknownSession, "no open session %q to hand off", id)
	}
	if ms.closing {
		return errf(KindUnknownSession, "session %q is closing; start a new one", id)
	}
	ms.queue = append(ms.queue, job{isHandoff: true, goal: goal, handoffDone: done})
	ms.cond.Signal()
	return nil
}

// Cancel cancels the turn running now on a session, and only that one: a turn
// still queued keeps its place. A session with no turn in flight is a no-op,
// still acknowledged — the signal was delivered to the session either way.
func (m *Manager) Cancel(id string) *Error {
	m.mu.Lock()
	ms := m.sessions[id]
	var cancel context.CancelFunc
	if ms != nil {
		cancel = ms.cancel
	}
	m.mu.Unlock()

	if ms == nil {
		return errf(KindUnknownSession, "no open session %q to cancel", id)
	}
	if cancel != nil {
		cancel()
	}
	return nil
}

// Usage reports an open session's usage now, including while a turn is
// running: the engine guards the numbers it reads for exactly this call.
func (m *Manager) Usage(id string) (engine.Usage, *Error) {
	m.mu.Lock()
	ms := m.sessions[id]
	var sess *engine.Session
	if ms != nil {
		sess = ms.sess
	}
	m.mu.Unlock()
	if ms == nil {
		return engine.Usage{}, errf(KindUnknownSession, "no open session %q", id)
	}
	if sess == nil { // StartAsync has not finished opening it: nothing spent yet
		return engine.Usage{}, nil
	}
	return sess.Usage(), nil
}

// Close queues the end of a session behind the turns it has already accepted, so
// they finish and answer first. It never waits: the worker does the closing, so
// a slow turn ahead of it cannot stall the caller's read loop. done is called
// from the worker once SessionEnded is written and the tree lock is released.
func (m *Manager) Close(id string, done func(*Error)) *Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.sessions[id]
	if ms == nil || ms.closing {
		return errf(KindUnknownSession, "no open session %q to close", id)
	}
	ms.closing = true
	ms.queue = append(ms.queue, job{isClose: true, closeDone: done})
	ms.cond.Signal()
	return nil
}

// finishClose ends one session on its own worker. The session leaves the map
// first, under the lock, so a concurrent Shutdown cannot close it a second time
// and its id is reusable the moment SessionEnded is written.
func (m *Manager) finishClose(ms *managed, j job) {
	m.mu.Lock()
	delete(m.sessions, ms.id)
	ms.closed = true
	m.mu.Unlock()

	err := ms.sess.Close(m.ctx)
	m.remember(ms)
	if err != nil {
		_, _ = fmt.Fprintf(m.stderr, "kopicode: closing session %q: %v\n", ms.id, err)
		j.closeDone(errf(KindInternal, "closing session %q: %v", ms.id, err))
		return
	}
	j.closeDone(nil)
}

// worker drains one session's queue in order until the session is closed. Each
// turn gets its own cancellable context, installed as the session's current-turn
// cancel before it runs and cleared after, so a Cancel always finds the turn
// running now.
func (m *Manager) worker(ms *managed) {
	defer m.wg.Done()
	m.mu.Lock()
	opening := ms.open != nil
	m.mu.Unlock()
	if opening && !m.openFirst(ms) {
		return
	}
	for {
		m.mu.Lock()
		for len(ms.queue) == 0 && !ms.closed {
			ms.cond.Wait()
		}
		if ms.closed {
			// Shutdown: abandon any queued turns (their client has gone) and
			// exit. A turn already running finished above before we got here.
			ms.queue = nil
			m.mu.Unlock()
			return
		}
		j := ms.queue[0]
		ms.queue = ms.queue[1:]
		if j.isClose {
			m.mu.Unlock()
			m.finishClose(ms, j)
			return
		}
		turnCtx, cancel := context.WithCancel(m.ctx)
		ms.cancel = cancel
		ms.busy = true
		m.mu.Unlock()

		if j.isHandoff {
			res, err := ms.sess.Handoff(turnCtx, j.goal)
			cancel()
			m.mu.Lock()
			ms.cancel = nil
			ms.busy = false
			m.mu.Unlock()
			switch {
			case errors.Is(err, engine.ErrNothingToHand):
				j.handoffDone(HandoffResult{}, errf(KindUsage, "%v", err))
			case err != nil:
				j.handoffDone(HandoffResult{}, errf(KindInternal, "handoff for session %q: %v", ms.id, err))
			default:
				j.handoffDone(HandoffResult{Session: ms.id, Goal: j.goal, Document: res.Document, Path: res.Path}, nil)
			}
			continue
		}

		if j.turn.Begin != nil {
			j.turn.Begin()
		}
		res, _ := ms.sess.Run(turnCtx, j.prompt)
		cancel()

		m.mu.Lock()
		ms.cancel = nil
		ms.busy = false
		ms.lastStop = res.Stop.String()
		m.mu.Unlock()

		out := TurnResult{
			Session:  ms.id,
			Stop:     res.Stop.String(),
			ExitCode: res.Stop.ExitCode(),
			Turns:    res.Turns,
			Usage:    ms.sess.Usage(),
		}
		if j.isStart {
			out.Record = ms.sess.Path()
			out.Instructions = ms.sess.Instructions()
		}
		j.turn.Done(out)
	}
}

// Shutdown ends every open session once the client has gone: it marks each
// closed, cancels its in-flight turn, wakes its worker, waits for the workers to
// exit, then closes each session so its SessionEnded is written — the record's
// other bookend, owed even to a session that was mid-turn when the client left.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	for _, ms := range m.sessions {
		ms.closed = true
		if ms.cancel != nil {
			ms.cancel()
		}
		ms.cond.Signal()
	}
	m.mu.Unlock()

	m.wg.Wait()

	m.mu.Lock()
	open := make([]*managed, 0, len(m.sessions))
	for _, ms := range m.sessions {
		open = append(open, ms)
	}
	m.sessions = map[string]*managed{}
	m.mu.Unlock()

	for _, ms := range open {
		if ms.sess == nil {
			continue
		}
		if err := ms.sess.Close(m.ctx); err != nil {
			_, _ = fmt.Fprintf(m.stderr, "kopicode: closing session %q: %v\n", ms.id, err)
		}
		m.remember(ms)
	}
}

// --- consent modes (ADR-0016, ADR-0017) --------------------------------------

// buildConsentOptions resolves the required consent_mode into the Consent /
// ConsentMode fields engine.Open reads. Every refusal is a usage error decided
// before engine.Open is ever called, the same ordering ADR-0007 decision 4
// holds every other surface to.
//
// Ask/AskMode are wired identically under every mode — ADR-0016 reopens only the
// Consenter/permission half of consent, not the ask tool's, so a declared
// AskPolicy still wins where set and the fixed headless refusal answers
// otherwise.
func (m *Manager) buildConsentOptions(p StartParams, opts *engine.Options) *Error {
	if p.ReadOnly && p.ConsentMode == ConsentAuto {
		return errf(KindUsage, "read_only cannot be combined with consent_mode %q: auto runs shell inside the "+
			"root unasked, and a shell line can write, so the session would not be read-only (ADR-0019); "+
			"use %q or %q", ConsentAuto, ConsentRemoteInteractive, ConsentUnattendedPolicy)
	}
	opts.ReadOnly = p.ReadOnly
	opts.PlanMode = p.PlanMode
	if err := engine.ValidateProtectedPaths(p.ProtectedPaths); err != nil {
		return errf(KindUsage, "protected_paths: %v", err)
	}
	opts.ProtectedPaths = p.ProtectedPaths
	if p.ConsentTimeout != 0 && p.ConsentMode != ConsentRemoteInteractive {
		// Nothing would consult it: only a live consent request waits on a
		// timeout. A caller who sent one is relying on it, so refuse rather than
		// ignore, the same rule never_allow is held to.
		return errf(KindUsage, "consent_timeout is only meaningful under consent_mode %q, which is the only "+
			"mode that waits for a live answer; got %q", ConsentRemoteInteractive, p.ConsentMode)
	}
	if len(p.NeverAllow) > 0 && p.ConsentMode != ConsentAuto {
		return errf(KindUsage, "never_allow only applies to consent_mode %q; this session declared %q "+
			"and nothing would consult the list", ConsentAuto, p.ConsentMode)
	}

	switch p.ConsentMode {
	case ConsentAuto:
		if err := engine.ValidateAutoNeverAllow(p.NeverAllow); err != nil {
			return errf(KindUsage, "never_allow: %v", err)
		}
		// The process-level --policy-file belongs to unattended_policy sessions
		// (ADR-0011) and stays out of this one: engine.Open refuses a Policy
		// beside ConsentAuto rather than guessing which answerer was meant.
		opts.Policy = nil
		opts.Consent = nil
		opts.ConsentMode = engine.ConsentAuto
		opts.AutoNeverAllow = p.NeverAllow

	case ConsentUnattendedPolicy:
		if !p.ContainmentProvided {
			return errf(KindUsage, "consent_mode is %q but containment_provided is not true; ADR-0011 "+
				"decision 4 requires the caller to explicitly acknowledge it is supplying real "+
				"process/container containment for this session", ConsentUnattendedPolicy)
		}
		// Policy (ADR-0011's declared allowlist) answers instead of Consent when
		// it is set on the base options; Consent stays nil either way. No human
		// is attributed a decision on either path (KAN-885).
		opts.ConsentMode = engine.ConsentUnattended

	case ConsentRemoteInteractive:
		if m.remote == nil {
			return errf(KindUsage, "consent_mode %q needs a way to ask the client, and this front end has "+
				"none; use %q or %q", ConsentRemoteInteractive, ConsentAuto, ConsentUnattendedPolicy)
		}
		// --policy-file belongs to unattended_policy sessions. Left set beside
		// the live consenter it makes engine.Open refuse the session as two
		// answerers for one question.
		opts.Policy = nil
		opts.Consent = m.remote(p.ID, p.ConsentTimeout)
		opts.ConsentMode = engine.ConsentRemote

	default:
		return errf(KindUsage, "a consent_mode of %q, %q or %q is required; got %q",
			ConsentRemoteInteractive, ConsentUnattendedPolicy, ConsentAuto, p.ConsentMode)
	}

	switch p.AskMode {
	case "":
	case AskModeRemote:
		if p.ConsentMode != ConsentRemoteInteractive {
			return errf(KindUsage, "ask_mode %q needs consent_mode %q: a session with no live client for "+
				"permissions has none for questions either (ADR-0020); got %q",
				AskModeRemote, ConsentRemoteInteractive, p.ConsentMode)
		}
		if m.remoteAsk == nil {
			return errf(KindUsage, "ask_mode %q needs a way to ask the client, and this front end has none", AskModeRemote)
		}
		// An explicit per-session opt-in outranks the process-wide --ask-policy-file,
		// the way remote_interactive outranks --policy-file: left set beside the live
		// answerer, Open would refuse the pair as two answerers for one question.
		opts.AskPolicy = nil
		opts.Ask = m.remoteAsk(p.ID, p.ConsentTimeout)
		opts.AskMode = engine.AskRemote
		return nil
	default:
		return errf(KindUsage, "ask_mode %q is not recognised; the only value is %q (or omit it)", p.AskMode, AskModeRemote)
	}

	if opts.AskPolicy == nil {
		// No declared ask policy: dead-end ask the way headless does, attributed
		// to the policy since nobody was asked (ADR-0009 decision 4).
		opts.Ask = DenyAsk
		opts.AskMode = engine.AskUnattended
	}
	// When AskPolicy is set, Ask must stay nil — Open refuses both at once — and
	// mustAnswerer attributes the answer to the policy on its own (KAN-1028).
	return nil
}

// DenyAsk answers every ask request by saying nobody is present — the same
// posture `run --print` takes (ADR-0009 decisions 2 and 4): there is nobody to
// ask, so the honest answer names that rather than inventing one, and it is not
// an error that ends the session.
func DenyAsk(context.Context, engine.AskRequest) (engine.AskAnswer, error) {
	return engine.AskAnswer{}, errors.New("no human is present to answer this question")
}
