package permission

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// Gate applies the engine's classification rules and routes what is left to a
// [Policy].
//
// The rules are fixed and are the same on every surface, because they are a
// property of the product rather than of the front end:
//
//   - run_shell always asks. Model-authored argv is the thing worth stopping,
//     and no location makes it routine.
//   - A write whose resolved target is outside the repo root always asks.
//     Inside it, writing is the agent's job.
//   - Reads never ask. Whether a read outside the root is permitted at all is
//     the tool layer's containment check, not a consent question — asking about
//     every file the agent opens produces a user who approves without reading,
//     which costs the shell prompt its meaning.
//
// What varies between surfaces is only the answer, and that is the [Policy].
//
// A Gate is safe for concurrent use: the loop dispatches tools concurrently and
// session grants are shared state.
type Gate struct {
	root     string
	resolver Resolver
	policy   Policy

	// readOnly refuses every write outright (ADR-0019). Set once at
	// construction by [Gate.SetReadOnly], before the gate is shared.
	readOnly bool

	// protected are the resolved paths a write may not land under (ADR-0037).
	// Set once by [Gate.SetProtected], before the gate is shared.
	protected []string

	// plan is plan mode (ADR-0034 amendment 1, KOP-258): file writes, shell and MCP
	// calls are all refused, in every consent mode, before any policy is asked. It
	// is atomic because the REPL's /plan flips it between turns while the loop may
	// be reading it, and leaving it is the person's act and never the model's.
	plan atomic.Bool

	mu     sync.Mutex
	grants map[grant]bool
}

// grant is the scope of a [VerdictAllowSession] answer: exact kind, exact
// detail. Widening this to a directory or a command prefix would turn one
// considered "yes" into standing consent for things the user never saw.
type grant struct {
	kind   Kind
	detail string
}

// New builds a gate rooted at root, resolving paths with resolver and
// answering with policy.
//
// root is resolved once, through the same resolver, so that a repo reached via
// a symlinked path is compared like for like — otherwise every write inside it
// looks like a write outside it, and the user is asked about all of them.
//
// A missing argument is an error rather than a permissive default: a gate built
// with no policy would have to invent an answer, and there is only one safe
// answer to invent.
func New(root string, resolver Resolver, policy Policy) (*Gate, error) {
	if root == "" {
		return nil, errors.New("permission: root is required")
	}
	if resolver == nil {
		return nil, errors.New("permission: resolver is required")
	}
	if policy == nil {
		return nil, errors.New("permission: policy is required")
	}
	abs, err := resolver.Resolve(root)
	if err != nil {
		return nil, fmt.Errorf("permission: resolving root %q: %w", root, err)
	}
	return &Gate{
		root:     abs,
		resolver: resolver,
		policy:   policy,
		grants:   map[grant]bool{},
	}, nil
}

// SetReadOnly makes the gate refuse every write — inside the root or outside it —
// without consulting the policy (ADR-0019). Shell is untouched: run_shell stays
// governed by the policy, and a read-only session is not a sandbox.
//
// It must be called before the gate is shared between goroutines; it is not
// guarded, because a session's read-only declaration is made once, at open.
func (g *Gate) SetReadOnly(readOnly bool) { g.readOnly = readOnly }

// SetPlan turns plan mode on or off. Unlike read-only, plan mode also refuses
// shell, since a shell line cannot be made read-only, so it holds under every
// consent mode, auto included.
func (g *Gate) SetPlan(on bool) { g.plan.Store(on) }

// Plan reports whether plan mode is on.
func (g *Gate) Plan() bool { return g.plan.Load() }

// ErrPlanMode is joined onto the refusal of a write, a shell command or an MCP
// call in plan mode, with ErrReadOnly so a caller that already handles the
// read-only refusal handles this too.
var ErrPlanMode = errors.New("session is in plan mode")

const planAdvice = "plan mode is on: read, search and plan, and do not change anything; the user ends it with /plan off"

// Root returns the resolved repo root the gate judges containment against.
func (g *Gate) Root() string { return g.root }

// Check decides whether a may proceed.
//
// The error is nil exactly when the outcome is allowed. Every other return
// wraps [ErrDenied], including the ordinary case of a user saying no, so a
// caller that checks only the error still fails closed — and the zero [Outcome]
// it would then be holding is itself a denial.
//
// ctx is first because this call blocks whenever consent is required and the
// policy asks a human. A cancelled context denies rather than proceeding: a
// turn the user just interrupted must not be the turn that runs the command.
func (g *Gate) Check(ctx context.Context, a Action) (Outcome, error) {
	return g.CheckRaised(ctx, a, nil)
}

// CheckRaised is [Gate.Check] that calls raised with the consent request at the
// moment it is raised, before the policy is asked (KOP-228). The policy may
// block on a person for as long as they take, and a caller that records the
// request only afterwards has nothing to show while it waits. raised is not
// called when no consent is needed or a session grant already answers. An error
// from raised denies the action: the request could not be recorded, so nothing
// proceeds on it. A nil raised is Check.
func (g *Gate) CheckRaised(ctx context.Context, a Action, raised func(Request) error) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, denied(err, "%s: cancelled before consent", a.Tool)
	}

	req, required, err := g.classify(a)
	if err != nil {
		return Outcome{}, err
	}
	if !required {
		return Outcome{Allowed: true}, nil
	}

	if g.granted(req) {
		return Outcome{
			Allowed:  true,
			Required: true,
			Request:  req,
			Decision: Decision{
				Verdict: VerdictAllow,
				Source:  SourcePolicy,
				Reason:  "already allowed for this session",
			},
		}, nil
	}

	if raised != nil {
		if err := raised(req); err != nil {
			return Outcome{}, denied(err, "%s: the consent request could not be recorded", a.Tool)
		}
	}
	dec, err := g.policy.Decide(ctx, req)
	if err != nil {
		return Outcome{}, denied(err, "%s: policy could not decide", a.Tool)
	}

	out := Outcome{Required: true, Request: req, Decision: dec}
	switch dec.Verdict {
	case VerdictAllow, VerdictAllowSession:
		// An unattributed approval is not an approval. Letting it through
		// would put a decision in the journal that no one can be held to.
		if dec.Source == SourceUnspecified {
			return Outcome{}, denied(ErrNoDecision, "%s: allowed by no one", a.Tool)
		}
		if dec.Verdict == VerdictAllowSession {
			g.record(req)
		}
		out.Allowed = true
		return out, nil
	case VerdictDeny:
		return out, denied(nil, "%s: %s", a.Tool, refusal(dec))
	case VerdictUnspecified:
		return Outcome{}, denied(ErrNoDecision, "%s", a.Tool)
	default:
		return Outcome{}, denied(ErrNoDecision, "%s: policy returned %s", a.Tool, dec.Verdict)
	}
}

// refusal renders a denial for the error message, falling back when the policy
// gave no reason.
func refusal(dec Decision) string {
	msg := dec.Reason
	if msg == "" {
		msg = "the user declined this; if it is unclear what they want instead, ask them"
	}
	if dec.Note != "" {
		msg += "; the user suggests instead: " + dec.Note
	}
	return msg
}

// classify applies the fixed rules. It reports whether consent is required and,
// when it is, the request to put to the policy.
//
// Every branch that cannot establish safety returns an error rather than
// falling through to "no consent required". The default case is the one that
// matters: an [Operation] nobody classified is denied outright, so adding one
// without deciding its rule breaks every use of it loudly instead of letting it
// through silently.
func (g *Gate) classify(a Action) (Request, bool, error) {
	switch a.Operation {
	case OperationRead:
		return Request{}, false, nil

	case OperationWrite:
		if g.plan.Load() {
			return Request{}, false, denied(errors.Join(ErrPlanMode, ErrReadOnly), "%s: file edits are refused: %s", a.Tool, planAdvice)
		}
		if g.readOnly {
			return Request{}, false, denied(ErrReadOnly, "%s: file edits are refused in a read-only session", a.Tool)
		}
		if a.Path == "" {
			return Request{}, false, denied(ErrInvalidAction, "%s: write with no path", a.Tool)
		}
		abs, err := g.resolver.Resolve(a.Path)
		if err != nil {
			return Request{}, false, denied(err, "%s: resolving %q", a.Tool, a.Path)
		}
		if _, hit := protectedBy(g.protected, abs); hit {
			return Request{}, false, denied(ErrProtectedPath, "%s: %s: %s", a.Tool, a.Path, protectedAdvice)
		}
		if contains(g.root, abs) {
			return Request{}, false, nil
		}
		return Request{
			ID:       a.ID,
			Kind:     KindWriteOutsideRoot,
			Reason:   fmt.Sprintf("writes outside the repo root (%s) require consent", g.root),
			Detail:   abs,
			Resolved: abs,
			Action:   a,
		}, true, nil

	case OperationShell:
		if g.plan.Load() {
			return Request{}, false, denied(errors.Join(ErrPlanMode, ErrReadOnly), "%s: shell is refused: %s", a.Tool, planAdvice)
		}
		if len(a.Command) == 0 {
			return Request{}, false, denied(ErrInvalidAction, "%s: shell with no command", a.Tool)
		}
		return Request{
			ID:     a.ID,
			Kind:   KindRunShell,
			Reason: "model-authored shell commands always require consent",
			Detail: strings.Join(a.Command, " "),
			Action: a,
		}, true, nil

	case OperationMCP:
		if a.MCPServer == "" || a.MCPTool == "" {
			return Request{}, false, denied(ErrInvalidAction, "%s: an MCP call with no server or tool", a.Tool)
		}
		// A server's tool may write anywhere, so a read-only session and a session
		// with protected paths cannot let one through (ADR-0046 decision 7).
		if g.plan.Load() {
			return Request{}, false, denied(errors.Join(ErrPlanMode, ErrReadOnly), "%s: MCP tools are refused: %s", a.Tool, planAdvice)
		}
		if g.readOnly {
			return Request{}, false, denied(ErrReadOnly, "%s: MCP tools are refused in a read-only session; they may write", a.Tool)
		}
		if len(g.protected) > 0 {
			return Request{}, false, denied(ErrProtectedPath, "%s: MCP tools are refused while paths are protected; the gate cannot see what they write", a.Tool)
		}
		return Request{
			ID:     a.ID,
			Kind:   KindMCPTool,
			Reason: "calls to an external MCP server's tools always require consent",
			Detail: a.MCPServer + "." + a.MCPTool + " " + a.MCPArgs,
			Action: a,
		}, true, nil

	case OperationUnspecified:
		return Request{}, false, denied(ErrUnknownOperation, "%s: no operation set", a.Tool)

	default:
		return Request{}, false, denied(ErrUnknownOperation, "%s: %s", a.Tool, a.Operation)
	}
}

// granted reports whether a previous [VerdictAllowSession] covers req.
func (g *Gate) granted(req Request) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.grants[grant{kind: req.Kind, detail: req.Detail}]
}

// record stores a session grant.
func (g *Gate) record(req Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.grants[grant{kind: req.Kind, detail: req.Detail}] = true
}

// contains reports whether the resolved path p lies within the resolved
// directory root, root itself counting as inside.
//
// It goes through filepath.Rel rather than a string prefix test. A prefix test
// calls "/repo-backup/x" a path inside "/repo", and gets the root "/" wrong on
// every input. Both arguments must already be absolute and symlink-free — that
// is the [Resolver]'s contract, and this function cannot check it.
func contains(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
