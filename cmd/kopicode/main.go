// Command kopicode is the interactive terminal coding agent.
//
// What is wired up is the model selection ADR-0007 settles — --model,
// --harness, and the precedence between the flag, .kopicode/config.toml and
// the built-in default — because an unrecognised model id has to be refused at
// startup rather than at the first provider request, and that refusal belongs
// to the front end.
//
// There are three session-driving surfaces over one engine. The interactive one
// is the repl sub-package; the headless one-shot is `run --print` in print.go;
// the resident one is `kopicode serve` in serve.go (ADR-0013), which holds a
// process open and drives sessions over a JSON-RPC stdio protocol for another
// agentic harness. This file is what connects any of them to a session: resolve
// the arm, open the session with
// engine.Open (or, for the REPL's --fork flag, engine.Fork — see openAndDriveSession),
// hand the surface the engine's event stream to render and its consent requests
// to answer, and map the stop onto an exit code. `kopicode sessions`
// (sessions.go, KAN-941) is the third command here and needs none of that: it
// only lists what engine.ListSessions finds under .kopicode/sessions, so a human
// or a script has somewhere to find a session id for --resume or --fork.
// Everything about *how* a session is assembled is the engine's, which is what
// ADR-0003 decision 3 means by driving it through its exported interface — this
// file imports internal/engine and internal/build and nothing else from
// internal/.
//
// See docs/SLICE-1.md for the scope of the first slice and docs/adr/ for the
// decisions this build starts from.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/leejianrong/kopicode/cmd/kopicode/lineedit"
	"github.com/leejianrong/kopicode/cmd/kopicode/repl"
	"github.com/leejianrong/kopicode/internal/build"
	"github.com/leejianrong/kopicode/internal/engine"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// commands are the subcommands this binary offers, and the map is the usage
// message's source so the two cannot disagree.
//
// `repl` is the interactive surface (ADR-0004) and `run` the headless one
// (docs/SLICE-1.md build step 14). They are two renderings of one event stream
// and not two engines: both open a session with engine.Open, both receive
// engine.Options.Events, and neither holds a transcript of its own — see
// print.go and cmd/kopicode/repl.
var commands = map[string]func(args []string, stdout, stderr io.Writer) int{
	"repl":     interactive,
	"run":      runPrint,
	"mcp":      mcpCmd,
	"serve":    serveCmd,
	"sessions": sessionsCmd,
	"version":  version,
}

// defaultCommand is what a bare `kopicode` does.
const defaultCommand = "repl"

// commandHelp is the subcommand list [usage] prints, in display order and with a
// one-line description each. It is the other half of what the [commands] map's
// own comment promised — the map decides what runs, this decides how the set is
// shown — and TestCommandHelpMatchesCommands holds the two to the same set so a
// command added to one without the other fails a test rather than going
// undiscoverable.
var commandHelp = []struct{ name, desc string }{
	{"repl", "start an interactive coding session (this is the default)"},
	{"run", "run one task headless and print the record as JSON (needs --print)"},
	{"serve", "hold a process open and drive sessions over JSON-RPC on stdio"},
	{"mcp", "serve kopicode as an MCP server on stdio, for MCP-capable agents"},
	{"sessions", "list this repository's past sessions (ids for --resume / --fork)"},
	{"version", "print the build version and commit (--json: with protocol and features)"},
}

// usage prints the top-level overview: what kopicode is, how it is invoked, and
// the subcommands it offers. It is what `kopicode -h`, `kopicode --help` and
// `kopicode help` print, and what an unknown command is shown alongside its
// error. Each subcommand's own flags are one `kopicode <command> -h` away — this
// view exists so a newcomer learns those commands are there at all.
func usage(w io.Writer) {
	say(w, "kopicode is a terminal coding agent.\n\n")
	say(w, "Usage:\n")
	say(w, "  kopicode [flags]              start the interactive REPL (--model, --harness, ...)\n")
	say(w, "  kopicode <command> [flags]    run one of the commands below\n\n")
	say(w, "Commands:\n")
	for _, c := range commandHelp {
		say(w, "  %-9s %s\n", c.name, c.desc)
	}
	say(w, "\nRun `kopicode <command> -h` for a command's own flags.\n")
}

// isHelpRequest reports whether arg is a bare, top-level request for the overview
// — `help`, `-h`, `--help`, `-help`. It is checked before [command] splits a
// subcommand off, so `kopicode -h` lists the subcommands rather than falling
// through to the REPL's flag set (which lists no commands at all).
func isHelpRequest(arg string) bool {
	switch arg {
	case "help", "-h", "--help", "-help":
		return true
	}
	return false
}

// run is main with its streams and its exit code in the open, so the whole
// binary is callable from a test.
func run(args []string, stdout, stderr io.Writer) int {
	// A top-level help request is not an error and is answered before a
	// subcommand is split off, so `kopicode -h` lists the subcommands (the REPL
	// flag set it would otherwise reach lists none). It goes to stdout and exits
	// 0: help was asked for, so producing it is success.
	if len(args) > 0 && isHelpRequest(args[0]) {
		usage(stdout)
		return exitSuccess
	}
	name, rest := command(args)
	cmd, ok := commands[name]
	if !ok {
		say(stderr, "kopicode: unknown command %q\n\n", name)
		usage(stderr)
		return exitUsage
	}
	return cmd(rest, stdout, stderr)
}

// say writes a message to one of the process's own streams.
//
// The write error is discarded, deliberately and in one place rather than at
// six call sites. A binary whose stderr has gone away — `kopicode 2>&-`, a
// closed pipe — has nowhere to report that it could not report something, and
// turning it into an exit code would make the most ordinary shell idiom look
// like a failure of the thing being run.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// command splits a subcommand off the front of args.
//
// A leading argument that starts with "-" is a flag, so `kopicode --model X`
// is the default command with a flag rather than a command named "--model".
// --version is spelled both ways because it is the one thing people type
// without reading anything first.
func command(args []string) (string, []string) {
	if len(args) == 0 {
		return defaultCommand, nil
	}
	switch args[0] {
	case "--version", "-version":
		return "version", args[1:]
	}
	if args[0][0] == '-' {
		return defaultCommand, args
	}
	return args[0], args[1:]
}

// version prints the identity the engine journals on SessionStarted, by the
// same call. Two ways of asking a binary who it is would eventually disagree,
// and the one nobody looks at would be the one in the record.
func version(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kopicode version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the identity, serve protocol version and feature list as one JSON object")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *asJSON {
		b, err := marshalCapabilities(currentCapabilities())
		if err != nil {
			say(stderr, "kopicode: %v\n", err)
			return exitHarness
		}
		say(stdout, "%s\n", b)
		return exitSuccess
	}
	say(stdout, "%s\n", build.Current())
	return exitSuccess
}

// interactive resolves the arm and starts the REPL over a session.
func interactive(args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("kopicode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	overrides := engine.BindSelectionFlags(fs)
	engine.BindLimitFlags(fs, overrides)
	engine.BindProviderURLFlag(fs, overrides)
	engine.BindProviderFlag(fs, overrides)
	overrides.Interactive = true
	overrides.UserConfig = true
	mode := fs.String("mode", "", "consent mode to start in: default (ask before shell and outside writes) or auto (see /mode); default_mode in the user config sets it when this is not given")
	debug := fs.Bool("debug", false, "engine diagnostics on stderr")
	protect := bindProtectFlag(fs)
	planFlag := fs.Bool("plan", false, "start in plan mode: the model can read and search but not write, run shell or call MCP tools; /plan off ends it")
	// --resume is deliberately minimal: the id of an existing session, and
	// nothing to help find one. `kopicode sessions` (KAN-941) is what finds
	// one; this flag stays a single string because resuming is one fact
	// about which session, not several.
	resume := fs.String("resume", "", "resume an existing session by id, instead of starting a new one")
	sessionID := bindSessionIDFlag(fs)
	// --fork's argument names both the source session and the turn to
	// branch from in one string rather than two flags
	// (--fork-from/--fork-turn), because a caller supplying one and
	// forgetting the other is exactly the disagreement one flag prevents —
	// see parseForkSource. It is one flag and not a bare bool alongside
	// --resume's own session-id string, because "which session, which
	// turn" is a fact about the source and engine.Fork already refuses a
	// caller who gets it wrong; this flag's only job is to carry it.
	// The placeholder is deliberately back-quoted onto <session-id>:<turn>: the
	// flag package renders the first back-quoted word in a usage string as the
	// value placeholder, so this shows `-fork <session-id>:<turn>`. Back-quoting
	// any other phrase (an earlier version quoted "kopicode sessions") would
	// hijack the placeholder into that phrase instead.
	fork := fs.String("fork", "", "branch a new session from an existing one's history at "+
		"`<session-id>:<turn>`, replacing the working tree's contents with it (WARNING: destructive; "+
		"see kopicode sessions to find a session id)")
	if err := fs.Parse(args); err != nil {
		// flag has already printed the error and the usage. A help request is not
		// an error: -h/--help exits 0, everything else is a usage error.
		if errors.Is(err, flag.ErrHelp) {
			return exitSuccess
		}
		return exitUsage
	}
	setupLogging(*debug, stderr)

	if *resume != "" && *fork != "" {
		say(stderr, "kopicode: --resume and --fork are mutually exclusive: --resume continues a "+
			"session's own record in place, --fork starts a brand-new one seeded from another "+
			"session's history\n")
		return exitUsage
	}
	var forkSrc *engine.ForkSource
	if *fork != "" {
		src, ferr := parseForkSource(*fork)
		if ferr != nil {
			say(stderr, "kopicode: %v\n", ferr)
			return exitUsage
		}
		forkSrc = &src
	}

	dir, err := os.Getwd()
	if err != nil {
		say(stderr, "kopicode: %v\n", err)
		return exitHarness
	}

	// Before anything else, per ADR-0007 decision 4: before a prompt is
	// assembled, before the journal is opened, before SessionStarted is
	// written. An unknown model is a configuration failure wearing a network
	// failure's clothes, and failing here means no half-session record exists
	// for a session that never started.
	selection, err := engine.ResolveSelection(dir, *overrides)
	if err != nil {
		say(stderr, "kopicode: %v\n", err)
		if engine.IsSelectionUsageError(err) {
			return exitUsage
		}
		return exitHarness
	}
	for _, n := range selection.Notes {
		say(stderr, "%s\n", n)
	}

	// Which rung of the precedence chain answered is diagnostics, not session
	// content: the journal records the resolved values because those identify
	// the arm (ADR-0007 §Consequences, and AGENTS.md on slog never duplicating
	// the journal).
	slog.Debug("arm resolved", "selection", selection)

	startMode := *mode
	if startMode == "" {
		startMode = selection.Settings.DefaultMode
	}
	if startMode != "" && startMode != repl.ModeDefault && startMode != repl.ModeAuto {
		say(stderr, "kopicode: --mode %q: the modes are default and auto\n", startMode)
		return exitUsage
	}
	protected, perr := protectedOptions(protect)
	if perr != nil {
		say(stderr, "kopicode: %v\n", perr)
		return exitUsage
	}
	newID, ierr := sessionIDOption(*sessionID, dir, *resume, *fork)
	if ierr != nil {
		say(stderr, "kopicode: %v\n", ierr)
		return exitUsage
	}
	opts := engine.Options{
		SessionID: newID,
		Dir:       dir, Selection: selection, StartAuto: startMode == repl.ModeAuto,
		AutoNeverAllow:   selection.Settings.AutoNeverAllow,
		UserInstructions: engine.UserAgentsPath(),
		ProtectedPaths:   protected,
		PlanMode:         *planFlag,
	}
	std := stdio(stderr)
	switch {
	case forkSrc != nil:
		// The confirmation runs after the arm resolved (an invocation that
		// would fail on an unknown model should fail before asking anyone
		// anything) and before anything is opened, locked or written —
		// engine.Fork's own read-only checks (does the source exist, does
		// the new id already have one) still run after this and before the
		// working tree is touched, so a confirmed fork that turns out to
		// name a bad source or turn still leaves the tree untouched.
		if !confirmFork(std, dir, *forkSrc) {
			return exitUsage
		}
		opts.Fork = forkSrc
		return forkSession(std, opts)
	case *resume != "":
		opts.SessionID = *resume
		opts.Resume = true
	}
	return session(std, opts)
}

// parseForkSource parses --fork's "<session-id>:<turn>" argument.
//
// One flag rather than --fork-from/--fork-turn: a session id and a turn are
// one fact about where to branch from, and two flags is the shape that lets
// a caller supply one and forget the other. The split is on the *last*
// colon rather than the first, so a caller-supplied session id containing
// one — unusual, since [engine.newSessionID]'s own ids never do, but
// [Options.SessionID] accepts any string — still splits correctly, because
// the turn itself is never anything but digits at the end.
func parseForkSource(raw string) (engine.ForkSource, error) {
	idx := strings.LastIndex(raw, ":")
	if idx <= 0 || idx == len(raw)-1 {
		return engine.ForkSource{}, fmt.Errorf(
			"--fork needs <session-id>:<turn>, for example --fork 20260819T101112Z-ab12cd34:2; got %q", raw)
	}
	id, turnStr := raw[:idx], raw[idx+1:]
	turn, err := strconv.Atoi(turnStr)
	if err != nil || turn < 0 {
		return engine.ForkSource{}, fmt.Errorf(
			"--fork's turn must be a non-negative integer; got %q in %q", turnStr, raw)
	}
	return engine.ForkSource{SessionID: id, Turn: turn}, nil
}

// forkConfirmPhrase is what confirmFork demands typed back in full. It names
// the operation rather than being a generic "yes", because the whole point
// is that it cannot be satisfied by the reflex a habitual [y/N] answer
// would supply.
const forkConfirmPhrase = "wipe and fork"

// confirmFork prints the destructive warning --fork implies and requires it
// typed back before anything on disk is touched.
//
// It is not [engine.ConsentRequest] machinery — see [repl.Confirm]'s own doc
// comment for why forking is a pre-session, human-only decision rather than
// a question the engine's permission gate could ever be asked. This
// function owns only the words; [repl.Confirm] owns how the question is put
// and answered, the same division main.go already holds session() to for
// everything else it prints.
func confirmFork(std streams, dir string, src engine.ForkSource) bool {
	lines := []string{
		"",
		"WARNING: --fork will DELETE every file directly under",
		"  " + dir,
		"except .git and .kopicode, and replace them with session " + src.SessionID + "'s",
		fmt.Sprintf("working tree as of turn %d. kopicode cannot undo this.", src.Turn),
		"",
	}
	if err := repl.Confirm(std.in, std.out, std.terminal, lines, forkConfirmPhrase); err != nil {
		say(std.err, "kopicode: fork cancelled; the working tree was not touched (%v)\n", err)
		return false
	}
	return true
}

// streams is where the REPL reads and writes, and how it tells whether it has a
// terminal.
//
// It is a parameter rather than os.Stdin and os.Stdout reached for directly, so
// that the whole front end — resolution, session, loop, exit code — is drivable
// from a test with the bytes captured. The two "is this a terminal" questions
// are answered by one value: see [stdio].
type streams struct {
	in       io.Reader
	out      io.Writer
	err      io.Writer
	terminal lineedit.Terminal
}

// stdio is the process's own streams.
//
// The terminal decides both halves, and they are different questions: whether
// input can be read a key at a time, and whether output may carry escapes.
// OSTerminal answers yes only when *both* ends are terminals, which is exactly
// the condition for each — `kopicode > transcript` with a keyboard attached
// must produce a file with no escapes in it.
func stdio(stderr io.Writer) streams {
	return streams{
		in:       os.Stdin,
		out:      os.Stdout,
		err:      stderr,
		terminal: lineedit.OSTerminal(os.Stdin, os.Stdout),
	}
}

// session opens a session with [engine.Open], drives the REPL over it, and
// reports the exit code.
//
// It takes the options rather than building them so that a test can supply a
// directory and a provider endpoint; everything about *how* a session is
// assembled is the engine's, which is the point of the constructor this calls.
func session(std streams, opts engine.Options) int {
	return openAndDriveSession(std, opts, engine.Open)
}

// forkSession opens a session with [engine.Fork] instead of [engine.Open],
// and otherwise drives it exactly as [session] does.
//
// It is a second, one-line function rather than a bool parameter on
// session, because the two constructors' signatures already agree —
// func(context.Context, engine.Options) (*engine.Session, error) — so the
// only thing that needs saying at the call site is which one, and a bool
// would still need a name explaining what it selects. main.go's --fork
// handling calls this after confirmFork, never before.
func forkSession(std streams, opts engine.Options) int {
	return openAndDriveSession(std, opts, engine.Fork)
}

// openAndDriveSession is [session] and [forkSession]'s shared body: build the loop,
// wire it to the engine's event stream and consent gate, open the session
// with whichever constructor the caller asked for, and drive it to an exit
// code.
//
// open is [engine.Open] or [engine.Fork]. Both refuse before touching
// anything when handed options meant for the other — Open on Options.Fork
// being set, Fork on it being nil — so a caller here that mismatched opts
// and open would get that refusal rather than a session started under the
// wrong intent; [session] and [forkSession] are what keep that mismatch
// from being possible to reach in the first place.
func openAndDriveSession(std streams, opts engine.Options, open func(context.Context, engine.Options) (*engine.Session, error)) int {
	stderr := std.err
	// The signal registration comes first and is undone last. Between these
	// two lines SIGINT no longer terminates the process — it cancels the
	// in-flight turn — and a binary that left it registered after the loop
	// finished would ignore a Ctrl-C it can no longer act on.
	interrupts, stopSignals := repl.Interrupts()
	defer stopSignals()

	// The loop and the session each need the other: the session announces its
	// own record through the loop, and the loop's turns call the session. The
	// two closures below tie the knot, and it is a knot rather than a cycle
	// because neither is invoked until Loop.Run — by which point sess is set,
	// or this function has already returned.
	var sess *engine.Session
	// ended is set once /handoff has closed sess and no replacement is running,
	// so the loop's own final Close does not close it a second time.
	ended := false

	loop, err := repl.New(repl.Config{
		In:          std.in,
		Out:         std.out,
		Interactive: std.terminal.IsInteractive(),
		Terminal:    std.terminal,
		Interrupts:  interrupts,
		MaxTurns:    opts.Selection.Config.MaxTurns,
		Turn: func(ctx context.Context, prompt string, _ repl.Surface) (engine.Result, error) {
			return sess.Run(ctx, prompt)
		},
		Close: func(ctx context.Context) error {
			if ended {
				return nil
			}
			return sess.Close(ctx)
		},
		Usage: func() engine.Usage { return sess.Usage() },
		Handoff: repl.HandoffControl{
			Draft: func(ctx context.Context, goal string) (repl.HandoffDraft, error) {
				res, err := sess.Handoff(ctx, goal)
				return repl.HandoffDraft{Document: res.Document, Path: res.Path}, err
			},
			Edit: handoffEditor(std),
			Read: engine.ReadHandoff,
			Start: func(ctx context.Context, doc string) (string, error) {
				// The old session is closed first: a working tree has one.
				next := opts
				next.SessionID, next.Resume, next.Fork = "", false, nil
				next.Handoff, next.ParentSession = doc, sess.ID()
				next.StartAuto = sess.Auto()
				if err := sess.Close(ctx); err != nil {
					return "", fmt.Errorf("closing the session before the handoff: %w", err)
				}
				ended = true
				fresh, err := engine.Open(ctx, next)
				if err != nil {
					return "", err
				}
				sess, ended = fresh, false
				return sess.ID(), nil
			},
		},
		Skills: func() ([]engine.Skill, []string) {
			return engine.DiscoverSkills(opts.Dir, opts.Selection.Settings.SkillsPaths)
		},
		Plan: repl.PlanControl{On: func() bool { return sess.Plan() }, Set: func(on bool) { sess.SetPlan(on) }},
		Mode: repl.ModeControl{
			Auto: func() bool { return sess.Auto() },
			Set:  func(auto bool) bool { return sess.SetAuto(auto) },
		},
	})
	if err != nil {
		say(stderr, "kopicode: %v\n", err)
		return exitHarness
	}

	opts.Events = loop.Render
	opts.Consent = loop.Ask
	// Switchable keeps loop.Ask as the asking side and adds auto beside it, so
	// /mode can move between them mid-session (ADR-0023). The consent mode stays
	// ConsentInteractive: a decision a person made is still stamped user, and
	// one auto made is stamped auto.
	opts.Switchable = true
	// Told to a new session once, so it need not list_dir to find them (ADR-0025).
	found, _ := engine.DiscoverSkills(opts.Dir, opts.Selection.Settings.SkillsPaths)
	for _, sk := range found {
		if !repl.IsBuiltinCommand(sk.Name) { // one that can never be invoked is not worth the model's attention
			opts.Skills = append(opts.Skills, sk)
		}
	}
	// opts.ConsentMode is left at its zero value, engine.ConsentInteractive: a
	// human is answering through loop.Ask, so every PermissionDecided this
	// session journals is stamped permission.SourceUser (KAN-885).
	opts.Ask = loop.AnswerAsk
	// opts.AskMode is left at its zero value, engine.AskInteractive, for the
	// identical reason: a human is answering through loop.AnswerAsk, so every
	// journal.AskAnswered this session journals is stamped "user"
	// (docs/adr/0009-ask-tool-contract.md decision 4).

	ctx := context.Background()
	sess, err = open(ctx, opts)
	if err != nil {
		// A missing credential is exit 4 and not exit 2. Exit 2 is ADR-0007
		// decision 4's case — an id this binary does not recognise, refused
		// before anything is opened — and stretching it to cover a machine that
		// is not set up would make the code that means "your command line was
		// wrong" also mean "your environment was". Nothing was opened either
		// way; the record of that is this message.
		if errors.Is(err, engine.ErrNoAPIKey) {
			say(stderr, "kopicode: %s is not set, so there is no provider to talk to\n", engine.APIKeyEnv)
			return exitHarness
		}
		if errors.Is(err, engine.ErrNoCustomAPIKey) {
			say(stderr, "kopicode: %s is not set; a custom provider url that is not loopback needs it, "+
				"and %s is never sent to another host\n", engine.CustomAPIKeyEnv, engine.APIKeyEnv)
			return exitHarness
		}
		if errors.Is(err, engine.ErrNoAnthropicKey) {
			say(stderr, "kopicode: %s is not set, so there is no Anthropic provider to talk to; "+
				"%s is never sent to it\n", engine.AnthropicAPIKeyEnv, engine.APIKeyEnv)
			return exitHarness
		}
		if errors.Is(err, engine.ErrNoCodexLogin) {
			say(stderr, "kopicode: %v\n", err)
			return exitHarness
		}
		// A --resume naming a session this repository has no record of is a
		// command-line mistake, not a harness failure: exit 2, and a message
		// that names the id and points at `kopicode sessions` rather than
		// surfacing the engine's own ErrConfig text (which mentions the internal
		// Options.Resume field a user has never heard of). Nothing was opened or
		// locked — the id simply did not resolve — so this is exit.go's exit 2
		// case exactly.
		if opts.Resume && errors.Is(err, engine.ErrConfig) {
			say(stderr, "kopicode: no session %q to resume in this repository; "+
				"run `kopicode sessions` to see the ids you can resume from\n", opts.SessionID)
			return exitUsage
		}
		// A working tree already running a session (docs/SLICE-1.md §8) lands
		// on exit 4 by the same argument: the command line was right and the
		// machine was busy. Exit 2's definition in exit.go rules it out in as
		// many words — "nothing was opened, locked or written". The error names
		// the holder, its record and the lock file itself, so there is no
		// second sentence for this front end to add.
		say(stderr, "kopicode: %v\n", err)
		return exitHarness
	}
	// The session id and the model are already on screen: the record's own
	// SessionStarted said them, and the surface renders it. What the record
	// cannot say is where it is, so that is the one line added here.
	loop.Notice("record: " + sess.Path())
	if sess.Auto() {
		loop.Notice("mode: auto. " + repl.AutoWarning())
	}

	stop, err := loop.Run(ctx)
	if err != nil {
		say(stderr, "kopicode: %v\n", err)
	}
	return stop.ExitCode()
}

// setupLogging puts engine diagnostics on stderr under --debug and discards
// them otherwise.
//
// Off by default, stderr rather than stdout because --print owns stdout, and
// engine-internal only: a logger that recorded session facts would be the
// parallel transcript ADR-0002 exists to prevent, arriving disguised as
// observability.
func setupLogging(debug bool, stderr io.Writer) {
	level := slog.LevelDebug
	out := io.Discard
	if debug {
		out = stderr
	} else {
		level = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})))
}

// handoffEditor is /handoff's editor hook: the person's $VISUAL or $EDITOR on a
// terminal, or nil when there is none to open, which /handoff says in words.
func handoffEditor(std streams) func(string) error {
	argv := editorCommand()
	if len(argv) == 0 || !std.terminal.IsInteractive() {
		return nil
	}
	return func(path string) error { return editFile(std, argv, path) }
}
