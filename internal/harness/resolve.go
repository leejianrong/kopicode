package harness

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/leejianrong/kopicode/internal/provider"
)

// Flag names, shared so the two front ends cannot drift.
//
// ADR-0007 decision 2 requires both flags on both surfaces, because setting the
// arm per invocation is the whole point of one binary serving every model. Two
// independently declared flags would eventually differ in a name or a default,
// and the difference would show up as a bench arm nobody could reproduce from
// the other binary.
const (
	FlagModel   = "model"
	FlagHarness = "harness"
	// FlagHarnessConfig names a declared harness-config file (ADR-0010). It sits
	// at the same precedence tier as [FlagHarness] — see [Overrides.HarnessConfig].
	FlagHarnessConfig = "harness-config"
)

// Overrides are the per-invocation values from the command line. An empty
// string means the flag was not given, which is what lets the config file be
// consulted next.
type Overrides struct {
	Model   string
	Harness string
	// HarnessConfig is a path to a declared harness-config file (ADR-0010): a
	// TOML document naming a built-in configuration as its base and overriding
	// specific fields, resolved into one concrete [Config]. It is the same
	// harness axis [Harness] chooses, expressed a different way, so naming both
	// on one invocation is a usage error rather than a silent precedence
	// (see [Resolve]).
	HarnessConfig string

	// MaxTurns overrides the harness's per-prompt turn cap (ADR-0022). Nil
	// means not given; zero or less is a usage error. It changes the configuration and so the hash: a longer
	// leash is a different arm.
	MaxTurns *int
	// TokenBudget overrides the session's cumulative token allowance
	// (ADR-0022). Nil means not given; a pointer to zero means unbounded.
	TokenBudget *int
	// StallThreshold overrides the stall detector's threshold (KAN-1971). Nil
	// means not given; a pointer to zero turns it off. Like the limits it changes
	// the configuration and so the hash.
	StallThreshold *int
	// OutputCap overrides the tool-output cap in bytes (KOP-179, ADR-0033). Nil
	// means not given; a pointer to zero shows the model every byte. Like the
	// limits it changes the configuration and so the hash.
	OutputCap *int
	// LeftoverNote turns on the leftover-name note (ADR-0039). False means not
	// given. Like the limits it changes the configuration and so the hash.
	LeftoverNote bool
	// CacheControl turns on the explicit cache marker (KOP-251). False means not
	// given. Like the limits it changes the configuration and so the hash.
	CacheControl bool
	// TurnWarning and ReminderEvery are --turn-warning and --reminder-every
	// (ADR-0034). Nil means unset, which is off.
	TurnWarning   *int
	ReminderEvery *int
	// Effort is --effort (KOP-255): "low", "medium" or "high". Empty means unset.
	Effort string
	// EditAftercare turns on the note for an edit that left code that can never
	// run (ADR-0040). False means not given. It changes the configuration and so
	// the hash.
	EditAftercare bool
	// Todo is --todo: offer the flat todo tool (ADR-0034).
	Todo bool
	// VerifyChangedOnly turns on verification only after a turn that changed the
	// tree (ADR-0042). False means not given. It changes the configuration and so
	// the hash.
	VerifyChangedOnly bool
	// UserConfig reads the user-level config.toml (ADR-0024) as the rung between
	// the repository's file and the built-in default. Only the human-facing front
	// ends set it: serve, mcp and kopibench resolve from flags, the repository
	// and the defaults alone, so one person's file cannot change what an
	// orchestrator or a benchmark run.
	UserConfig bool
	// ProviderURL is --provider-url (ADR-0027): a custom endpoint. The user
	// file's `provider_url` is the next rung, read only when UserConfig is set.
	ProviderURL string
	// Provider is --provider (ADR-0035): a provider family other than OpenRouter,
	// `codex`. The user file's `provider` is the next rung, read only when
	// UserConfig is set. Naming it together with a provider URL is a usage error.
	Provider string
	// Interactive says a person is at the keyboard (the REPL). Unless MaxTurns
	// is given or the harness is a declared config that chose its own, the turn
	// cap is then [InteractiveMaxTurns] rather than the corpus's 20.
	Interactive bool
}

// InteractiveMaxTurns is the per-prompt turn cap for a REPL session (ADR-0022).
// The built-in 20 is the benchmark corpus's cap (ADR-0005 §6) and stays the
// default everywhere a number is compared.
const InteractiveMaxTurns = 100

// DefaultStallThreshold is the stall detector's setting in the REPL (KAN-1971).
// Three is the smallest count that is not an honest retry: one repeat is a
// model checking its work, two is a model being careful.
const DefaultStallThreshold = 3

// DefaultOutputCap is how much of one run_shell or grep result a REPL session
// shows the model (KOP-179, ADR-0033): about 8k tokens. A failing test log that
// size is whole; it takes a build or a grep over a tree to pass it.
const DefaultOutputCap = 32 * 1024

// BindLimits registers --max-turns and --token-budget on fs, filling o.
// Only the human-facing front ends call it; kopibench's arms are fixed.
func BindLimits(fs *flag.FlagSet, o *Overrides) {
	fs.Func("max-turns", "turns the agent may take per prompt (default 100 in the REPL, 20 in run --print)", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("want a number of turns, 1 or more")
		}
		o.MaxTurns = &n
		return nil
	})
	fs.Func("token-budget", "tokens (prompt+completion) a session may spend; 0 is unbounded", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("want a count of tokens, 0 or more")
		}
		o.TokenBudget = &n
		return nil
	})
	fs.Func("output-cap", "bytes of a run_shell or grep result the model is shown before the middle is left out; the journal keeps it all (default 32768 in the REPL, 0 = show everything, the default elsewhere)", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("want a count of bytes, 0 (off) or more")
		}
		o.OutputCap = &n
		return nil
	})
	fs.BoolFunc("leftover-note", "after a passing verification, tell the model once if a name its own edits removed is still in the tree (off by default)", func(string) error {
		o.LeftoverNote = true
		return nil
	})
	fs.BoolFunc("cache-control", "mark the system message and the last user or assistant message with an ephemeral cache breakpoint, for a route that caches only on an explicit marker (off by default; a route that does not use it ignores it)", func(string) error {
		o.CacheControl = true
		return nil
	})
	fs.Func("turn-warning", "tell the model how many turns it has left when that many remain for a prompt, and again at one (off by default)", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("want a count of turns, 0 (off) or more")
		}
		o.TurnWarning = &n
		return nil
	})
	fs.Func("reminder-every", "append a reminder of the task to a tool result every this many turns, and after a failed verification (off by default)", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("want a count of turns, 0 (off) or more")
		}
		o.ReminderEvery = &n
		return nil
	})
	fs.Func("effort", "reasoning effort to ask for: low, medium or high (default: the model's own). Sent to OpenRouter and the Codex provider, not to a custom --provider-url", func(v string) error {
		if err := ValidateEffort(v); err != nil {
			return err
		}
		o.Effort = v
		return nil
	})
	fs.BoolFunc("todo", "offer the model a flat todo tool whose one call replaces the whole list, shown in the REPL (off by default)", func(string) error {
		o.Todo = true
		return nil
	})
	fs.BoolFunc("edit-aftercare", "tell the model when an edit it just made left a Python line that can never run (off by default)", func(string) error {
		o.EditAftercare = true
		return nil
	})
	fs.BoolFunc("verify-changed-only", "run forced verification only after a turn whose tool calls changed the working tree, so a read-only shell call is not verified (off by default)", func(string) error {
		o.VerifyChangedOnly = true
		return nil
	})
	fs.Func("stall-threshold", "tell the model it is stuck after this many identical calls with the same result, or failed edits to one file, in a row (default 3 in the REPL, 0 = off elsewhere)", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("want a count, 0 (off) or more")
		}
		o.StallThreshold = &n
		return nil
	})
}

// BindProviderURL registers --provider-url on fs, filling o (ADR-0027). The
// human-facing front ends and serve/mcp call it; kopibench does not, because a
// benchmark arm is always pinned.
func BindProviderURL(fs *flag.FlagSet, o *Overrides) {
	fs.StringVar(&o.ProviderURL, FlagProviderURL, "",
		"send requests to this OpenAI-compatible endpoint instead of OpenRouter, for a local model or a proxy "+
			"(unpinned, never a benchmark arm; the key is KOPICODE_PROVIDER_API_KEY, optional on loopback; needs --model)")
}

// BindProvider registers --provider on fs, filling o (ADR-0035). Only the REPL
// and `run --print` call it: serve and mcp must not let one person's subscription
// serve other people's sessions, and kopibench's arms are always pinned.
func BindProvider(fs *flag.FlagSet, o *Overrides) {
	fs.StringVar(&o.Provider, FlagProvider, "",
		"use a provider family other than OpenRouter: codex is a ChatGPT/Codex subscription, read from Codex CLI's "+
			"login; anthropic is a direct Anthropic API key from ANTHROPIC_API_KEY (both unpinned, never a benchmark arm; "+
			"need --model; for your own development use)")
}

// Bind registers --model, --harness and --harness-config on fs and returns
// where their values will land. Call fs.Parse afterwards.
//
// The flag package accepts both -model and --model, so ADR-0007's spelling
// works as written.
func Bind(fs *flag.FlagSet) *Overrides {
	var o Overrides
	fs.StringVar(&o.Model, FlagModel, "", "model id to run this session (default "+DefaultModelID+")")
	fs.StringVar(&o.Harness, FlagHarness, "", "harness configuration name (default: whatever the model maps to)")
	fs.StringVar(&o.HarnessConfig, FlagHarnessConfig, "",
		"path to a declared harness-config file (ADR-0010; overrides --harness, local-only)")
	return &o
}

// Source names where a resolved value came from.
//
// It is diagnostics and not session content: the journal records the *resolved*
// model, pin and hash, because those identify the arm, and which of flag, config
// or default supplied them belongs to slog (ADR-0007 §Consequences, and
// AGENTS.md on slog never duplicating the journal).
type Source string

const (
	// SourceFlag is --model or --harness on this invocation.
	SourceFlag Source = "flag"
	// SourceFile is a key in .kopicode/config.toml.
	SourceFile Source = "config"
	// SourceUser is a key in the user-level config.toml (ADR-0024).
	SourceUser Source = "user_config"
	// SourceDefault is the built-in default.
	SourceDefault Source = "default"
	// SourceRegistry is the harness configuration the model's registry row
	// names, which is the default for the harness axis specifically.
	SourceRegistry Source = "registry"
)

// Selection is the resolved arm: the three values ADR-0007 decision 7 says
// identify one, plus the hash the bench runner pools on.
//
// This is what the engine loop needs in order to write journal.SessionStarted —
// ModelID, Pin and HarnessConfigHash map onto its model_id, provider and
// harness_config_hash fields — and what a provider request needs in order to be
// pinned. It is a value: resolving twice from the same inputs produces the same
// Selection, and nothing here is stateful.
type Selection struct {
	// ModelID is the resolved model id, in the provider's canonical spelling.
	ModelID string
	// Pin is the routing every request in this session declares.
	Pin provider.Pin
	// Config is the resolved harness configuration.
	Config Config
	// ContextWindow is the model's context size in tokens, or 0 when the
	// registry does not know it. It is metadata about the model and is not in
	// the hash: it changes nothing the harness does.
	ContextWindow int
	// HarnessConfigHash is Config.Hash, carried so the engine does not have to
	// recompute it per event and so two events in one session cannot disagree.
	HarnessConfigHash string
	// Verify is the forced-verification command .kopicode/config.toml named, or
	// nil when it named none and discovery answers instead (docs/SLICE-1.md §5).
	//
	// The *command* is not in the hash and the *source* is: two repositories that
	// name different commands are still the same arm, because the harness did the
	// same thing in both — it ran what the repository said. A run that discovered
	// its command is a different arm, because the harness decided rather than
	// obeyed, and [Config.Verification.Source] carries exactly that distinction
	// into the preimage.
	Verify []string

	// ConfigFilePath is the config file the resolution read, or "" when there
	// was none. Diagnostics only.
	ConfigFilePath string
	// HarnessConfigPath is the declared harness-config file the resolution read
	// (ADR-0010), or "" when the harness came from a built-in configuration.
	// Diagnostics only; the resolved [Config] and its hash are what identify the
	// arm, and [Config.Name] already carries the [DeclaredConfigNamePrefix].
	HarnessConfigPath string
	// Settings are the resolved values that are not part of the arm (ADR-0024).
	Settings Settings
	// ProviderURL is the validated custom endpoint (ADR-0027), or "" for
	// OpenRouter. When set the Pin is empty, the context window is unknown and
	// the configuration name starts with [CustomConfigNamePrefix].
	ProviderURL string
	// Provider is the provider family (ADR-0035), or "" for OpenRouter. When
	// set the Pin is empty, the context window is unknown and the configuration
	// name starts with [CodexConfigNamePrefix].
	Provider string
	// Notes are one-line messages for the person that a front end prints once
	// at startup, such as an option the chosen provider ignores. Diagnostics
	// only: not in the hash and not in the journal.
	Notes []string

	// ModelSource and HarnessSource say which rung of the precedence chain
	// supplied each value. Diagnostics only — see [Source].
	ModelSource   Source
	HarnessSource Source
}

// Settings are what the config files say about how a session behaves for a
// person, as opposed to which arm it is. None of it is in the hash.
type Settings struct {
	// DefaultMode is "default", "auto", or "" when no file chose one.
	DefaultMode string
	// AutoNeverAllow is the user file's entries followed by the repository's.
	AutoNeverAllow []string
	// SkillsPaths are the user file's extra skill directories.
	SkillsPaths []string
	// UserConfigPath is the user file that was read, or "". Diagnostics only.
	UserConfigPath string
}

// LogValue renders a selection for slog.
//
// Grouped and explicit rather than reflected, so a field added to [Selection]
// does not silently start appearing in a log line. There is nothing
// credential-shaped here and there is nowhere to put one: this type holds a
// model id, a pin, a configuration and a few provenance labels.
func (s Selection) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("model_id", s.ModelID),
		slog.String("model_source", string(s.ModelSource)),
		slog.String("harness", s.Config.Name),
		slog.String("harness_source", string(s.HarnessSource)),
		slog.String("harness_config_hash", s.HarnessConfigHash),
		slog.String("pin", s.Pin.String()),
		slog.String("config_file", s.ConfigFilePath),
		slog.String("harness_config_file", s.HarnessConfigPath),
	)
}

// UsageError is a startup failure the user can fix by typing something else.
//
// It is a distinct type because it is a distinct exit code: ADR-0007 decision 4
// makes an unrecognised model id exit 2, the usage code docs/SLICE-1.md step 14
// documents, and never a provider error. A front end asks [IsUsageError] and
// picks its exit code from the answer rather than mapping error strings.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

func usagef(format string, args ...any) *UsageError {
	return &UsageError{msg: fmt.Sprintf(format, args...)}
}

// IsUsageError reports whether err is a startup usage error — exit 2.
func IsUsageError(err error) bool {
	var u *UsageError
	return errors.As(err, &u)
}

// Resolve works out which arm this invocation is, from the flags and the
// repository's config file.
//
// dir is where the session was started; the config file is looked for from
// there upwards (see [LoadFileConfig]).
//
// Precedence is ADR-0007 decision 2, highest first: the flag, then the config
// file, then the built-in default. There is deliberately no environment variable
// at any position — decision 3, on provenance: a flag is in the shell history
// and the CI job log and a config key shows up in a diff, while an environment
// variable is ambient and invisible in both, which is the standard mechanism by
// which "I ran the same command and got a different number" happens. The
// asymmetry with OPENROUTER_API_KEY points the other way and is also deliberate:
// a credential must live in the environment precisely because it must not be
// written to a file anyone can commit.
//
// # Ordering
//
// Every failure here happens before a session exists. Nothing in this package
// opens the journal, takes the repository lock, assembles a prompt or contacts a
// provider, so ADR-0007 decision 4's "before anything else" is a property of
// what this function *can* do rather than of where a front end happens to call
// it. TestRefusalWritesNothing and the front ends' integration test hold the
// observable half: a refused invocation leaves the working tree exactly as it
// found it.
func Resolve(dir string, o Overrides) (Selection, error) {
	file, err := LoadFileConfig(dir)
	if err != nil {
		return Selection{}, err
	}

	var user FileConfig
	if o.UserConfig {
		if user, err = LoadUserConfig(); err != nil {
			return Selection{}, err
		}
		if user.MCP, err = LoadUserMCP(); err != nil {
			return Selection{}, err
		}
	}

	modelID, modelSource := pick(o.Model, file.Model, DefaultModelID, SourceDefault)
	if o.Model == "" && file.Model == "" && user.Model != "" {
		modelID, modelSource = user.Model, SourceUser
	}

	providerURL := o.ProviderURL
	if providerURL == "" {
		providerURL = user.ProviderURL
	}
	providerName := o.Provider
	if providerName == "" {
		providerName = user.Provider
	}
	if providerName != "" {
		if err := ValidateProvider(providerName); err != nil {
			return Selection{}, err
		}
		if providerURL != "" {
			return Selection{}, usagef("both a provider (%q) and a provider url are set; they are two different "+
				"routes, name one", providerName)
		}
		if modelSource == SourceDefault {
			return Selection{}, usagef("the %s provider needs a model: the id %q is OpenRouter's, "+
				"pass --model with a model that provider serves", providerName, DefaultModelID)
		}
		prefix := CodexConfigNamePrefix
		if providerName == ProviderAnthropic {
			prefix = AnthropicConfigNamePrefix
		}
		return resolveUnpinned(dir, o, file, user, prefix, providerName, "", modelID, modelSource)
	}
	if providerURL != "" {
		if modelSource == SourceDefault {
			return Selection{}, usagef("a custom provider url needs a model: the id %q is OpenRouter's, "+
				"pass --model with the name your endpoint serves", DefaultModelID)
		}
		validated, err := ValidateProviderURL(providerURL)
		if err != nil {
			return Selection{}, err
		}
		return resolveUnpinned(dir, o, file, user, CustomConfigNamePrefix, "", validated, modelID, modelSource)
	}

	entry, ok := Lookup(modelID)
	if !ok {
		configPath := file.Path
		if modelSource == SourceUser {
			configPath = user.Path
		}
		return Selection{}, unknownModel(modelID, modelSource, configPath)
	}

	cfg, harnessSource, declaredPath, err := resolveHarness(dir, o, file, entry)
	if err != nil {
		return Selection{}, err
	}

	// The registered configuration says the command is discovered, because that
	// is what the harness does by default. A repository that names one has
	// changed what the harness does, so it changes the configuration and
	// therefore the hash — which is the behaviour Verification.Source was
	// declared for, and the reason it is in the preimage at all.
	//
	// The hash is recomputed from the amended value rather than read off the
	// registry: a Selection whose Config and HarnessConfigHash disagreed would be
	// an arm identified by a value it is not.
	if len(file.Verify) > 0 {
		cfg.Verification.Source = VerificationConfigured
	}

	if o.MaxTurns != nil && *o.MaxTurns < 1 {
		return Selection{}, usagef("max turns is %d; want 1 or more (an unbounded loop is the failure the cap exists to prevent)", *o.MaxTurns)
	}
	switch {
	case o.MaxTurns != nil:
		cfg.MaxTurns = *o.MaxTurns
	case o.Interactive && declaredPath == "":
		cfg.MaxTurns = InteractiveMaxTurns
	}
	if o.TokenBudget != nil {
		if *o.TokenBudget < 0 {
			return Selection{}, usagef("token budget is %d; want 0 (unbounded) or more", *o.TokenBudget)
		}
		cfg.TokenBudget = *o.TokenBudget
	}
	switch {
	case o.StallThreshold != nil:
		cfg.StallThreshold = *o.StallThreshold
	case o.Interactive && declaredPath == "":
		cfg.StallThreshold = DefaultStallThreshold
	}
	switch {
	case o.OutputCap != nil:
		cfg.OutputCap = *o.OutputCap
	case o.Interactive && declaredPath == "":
		cfg.OutputCap = DefaultOutputCap
	}
	if o.LeftoverNote {
		cfg.LeftoverNote = true
	}
	if o.CacheControl {
		cfg.CacheControl = true
	}
	if o.Effort != "" {
		cfg.Effort = o.Effort
	}
	if o.TurnWarning != nil {
		cfg.TurnWarning = *o.TurnWarning
	}
	if o.ReminderEvery != nil {
		cfg.ReminderEvery = *o.ReminderEvery
	}
	if o.EditAftercare {
		cfg.EditAftercare = true
	}
	if o.Todo {
		cfg.Todo = true
	}
	if o.VerifyChangedOnly {
		cfg.VerifyChangedOnly = true
	}

	cfg.Hooks = user.hooks()
	cfg.MCP = user.MCP

	return Selection{
		ModelID:           entry.ModelID,
		Pin:               entry.Pin,
		ContextWindow:     entry.ContextWindow,
		Config:            cfg,
		HarnessConfigHash: cfg.Hash(),
		Verify:            file.Verify,
		ConfigFilePath:    file.Path,
		HarnessConfigPath: declaredPath,
		Settings: Settings{
			DefaultMode:    user.DefaultMode,
			AutoNeverAllow: append(append([]string(nil), user.AutoNeverAllow...), file.AutoNeverAllow...),
			SkillsPaths:    user.SkillsPaths,
			UserConfigPath: user.Path,
		},
		ModelSource:   modelSource,
		HarnessSource: harnessSource,
	}, nil
}

// resolveUnpinned is [Resolve] for a route nobody pinned: a custom provider URL
// (ADR-0027) or the Codex provider (ADR-0035). The caller has validated the URL
// and checked that a model was named.
//
// The model id is whatever the route calls it, so the registry is not consulted.
// The harness configuration is the one --harness picks, else the default model's.
// It is renamed with namePrefix, which changes the hash: this run is not an arm
// of anything registered. No pin is declared, and the context window is unknown
// rather than guessed (ADR-0021).
func resolveUnpinned(dir string, o Overrides, file, user FileConfig, namePrefix, providerName, providerURL, modelID string, modelSource Source) (Selection, error) {
	base, _ := Lookup(DefaultModelID)
	cfg, harnessSource, declaredPath, err := resolveHarness(dir, o, file, base)
	if err != nil {
		return Selection{}, err
	}
	cfg.Name = namePrefix + cfg.Name
	if len(file.Verify) > 0 {
		cfg.Verification.Source = VerificationConfigured
	}
	if o.MaxTurns != nil && *o.MaxTurns < 1 {
		return Selection{}, usagef("max turns is %d; want 1 or more", *o.MaxTurns)
	}
	switch {
	case o.MaxTurns != nil:
		cfg.MaxTurns = *o.MaxTurns
	case o.Interactive && declaredPath == "":
		cfg.MaxTurns = InteractiveMaxTurns
	}
	if o.TokenBudget != nil {
		if *o.TokenBudget < 0 {
			return Selection{}, usagef("token budget is %d; want 0 (unbounded) or more", *o.TokenBudget)
		}
		cfg.TokenBudget = *o.TokenBudget
	}
	switch {
	case o.StallThreshold != nil:
		cfg.StallThreshold = *o.StallThreshold
	case o.Interactive && declaredPath == "":
		cfg.StallThreshold = DefaultStallThreshold
	}
	switch {
	case o.OutputCap != nil:
		cfg.OutputCap = *o.OutputCap
	case o.Interactive && declaredPath == "":
		cfg.OutputCap = DefaultOutputCap
	}
	if o.LeftoverNote {
		cfg.LeftoverNote = true
	}
	if o.CacheControl {
		cfg.CacheControl = true
	}
	if o.Effort != "" {
		cfg.Effort = o.Effort
	}
	if o.TurnWarning != nil {
		cfg.TurnWarning = *o.TurnWarning
	}
	if o.ReminderEvery != nil {
		cfg.ReminderEvery = *o.ReminderEvery
	}
	if o.EditAftercare {
		cfg.EditAftercare = true
	}
	if o.Todo {
		cfg.Todo = true
	}
	if o.VerifyChangedOnly {
		cfg.VerifyChangedOnly = true
	}
	cfg.Hooks = user.hooks()
	cfg.MCP = user.MCP
	return Selection{
		ModelID:           modelID,
		Config:            cfg,
		HarnessConfigHash: cfg.Hash(),
		Verify:            file.Verify,
		ConfigFilePath:    file.Path,
		HarnessConfigPath: declaredPath,
		Settings: Settings{
			DefaultMode:    user.DefaultMode,
			AutoNeverAllow: append(append([]string(nil), user.AutoNeverAllow...), file.AutoNeverAllow...),
			SkillsPaths:    user.SkillsPaths,
			UserConfigPath: user.Path,
		},
		ProviderURL:   providerURL,
		Provider:      providerName,
		Notes:         effortNotes(cfg.Effort, providerURL, providerName),
		ModelSource:   modelSource,
		HarnessSource: harnessSource,
	}, nil
}

// resolveHarness resolves the harness axis: which configuration this arm runs,
// where the choice came from, and — when the choice is a declared config
// (ADR-0010) — the file it was read from.
//
// The axis has two spellings at each of two rungs: a built-in name (--harness,
// or `harness =`) and a declared-config path (--harness-config, or
// `harness_config =`). The two are the same axis, so naming both at one rung is
// a usage error rather than a silent precedence. Between rungs the flag beats
// the file (ADR-0007 decision 2), and the built-in registry default answers when
// neither rung speaks. A declared path is resolved relative to the directory of
// whatever named it — the session dir for the flag, the config file's own
// directory for the file key — so `harness_config = "x.toml"` means "next to
// this config file".
func resolveHarness(dir string, o Overrides, file FileConfig, entry Entry) (Config, Source, string, error) {
	// Flag rung: exactly one of --harness / --harness-config.
	if o.Harness != "" && o.HarnessConfig != "" {
		return Config{}, "", "", usagef("--%s and --%s both choose the harness, and they are two "+
			"ways to name it rather than a precedence; pass one, not both", FlagHarness, FlagHarnessConfig)
	}
	if o.HarnessConfig != "" {
		return loadDeclaredAt(dir, o.HarnessConfig, SourceFlag)
	}
	if o.Harness != "" {
		return builtinByName(o.Harness, SourceFlag, file.Path)
	}

	// File rung: exactly one of harness / harness_config.
	if file.Harness != "" && file.HarnessConfig != "" {
		return Config{}, "", "", usagef("%s: `harness` and `harness_config` both choose the harness, "+
			"and they are two ways to name it rather than a precedence; set one, not both", file.Path)
	}
	if file.HarnessConfig != "" {
		// A relative path is resolved against the config file's own directory, so
		// a declared config named there lives beside the config file that names it.
		return loadDeclaredAt(filepath.Dir(file.Path), file.HarnessConfig, SourceFile)
	}
	if file.Harness != "" {
		return builtinByName(file.Harness, SourceFile, file.Path)
	}

	// Neither rung speaks: the model's registry row supplies the default.
	return builtinByName(entry.HarnessConfig, SourceRegistry, file.Path)
}

// loadDeclaredAt reads a declared harness config at path, resolving a relative
// path against base, and reports it as coming from source.
func loadDeclaredAt(base, path string, source Source) (Config, Source, string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	cfg, err := LoadDeclaredConfig(path)
	if err != nil {
		return Config{}, "", "", err
	}
	return cfg, source, path, nil
}

// builtinByName looks up a built-in configuration by name, turning a miss into
// the same refusal the whole selection chain uses.
func builtinByName(name string, source Source, configPath string) (Config, Source, string, error) {
	cfg, ok := ConfigByName(name)
	if !ok {
		return Config{}, "", "", unknownHarness(name, source, configPath)
	}
	return cfg, source, "", nil
}

// pick applies the precedence chain to one axis and reports which rung answered.
func pick(fromFlag, fromFile, fallback string, fallbackSource Source) (string, Source) {
	switch {
	case fromFlag != "":
		return fromFlag, SourceFlag
	case fromFile != "":
		return fromFile, SourceFile
	default:
		return fallback, fallbackSource
	}
}

// unknownModel is ADR-0007 decision 4's error: it names the requested id, says
// where the id came from, lists the supported set and offers a near match when
// one is honest.
//
// Where it came from is in the message because the three rungs fail in different
// places — a flag is fixed by retyping the command, a config key by editing a
// file that may be several directories up — and a message that does not say
// which one it read sends the reader looking in the wrong place.
func unknownModel(modelID string, source Source, configPath string) *UsageError {
	var b strings.Builder
	fmt.Fprintf(&b, "unknown model %q (from %s)", modelID, sourceDescription(source, FlagModel, configPath))

	if suggestion := nearest(modelID, SupportedModels()); suggestion != "" {
		fmt.Fprintf(&b, "\n\ndid you mean %q?", suggestion)
	}

	b.WriteString("\n\nsupported models:")
	for _, id := range SupportedModels() {
		fmt.Fprintf(&b, "\n  %s", id)
	}
	b.WriteString("\n\nadding a model is a registry row and a pull request " +
		"(docs/adr/0007-model-selection-and-harness-config-shape.md decision 5)")

	return &UsageError{msg: b.String()}
}

// unknownHarness is the same refusal for the harness axis. --harness can select
// any *registered* configuration and nothing else: users do not author one.
func unknownHarness(name string, source Source, configPath string) *UsageError {
	var b strings.Builder
	fmt.Fprintf(&b, "unknown harness configuration %q (from %s)", name, sourceDescription(source, FlagHarness, configPath))

	if suggestion := nearest(name, ConfigNames()); suggestion != "" {
		fmt.Fprintf(&b, "\n\ndid you mean %q?", suggestion)
	}

	b.WriteString("\n\nharness configurations are compiled in, not written by you:")
	for _, n := range ConfigNames() {
		fmt.Fprintf(&b, "\n  %s", n)
	}

	return &UsageError{msg: b.String()}
}

func sourceDescription(source Source, flagName, configPath string) string {
	switch source {
	case SourceFlag:
		return "--" + flagName
	case SourceFile:
		if configPath != "" {
			return configPath
		}
		return ConfigDirName + "/" + ConfigFileName
	case SourceUser:
		if configPath != "" {
			return configPath
		}
		return "the user config"
	case SourceDefault:
		// Reachable only if the built-in default names a model this binary does
		// not register, which is a bug in the binary and not in what the user
		// typed. Say so rather than implying they typed it.
		return "the built-in default, which is a bug in this binary"
	case SourceRegistry:
		return "this model's registry row, which is a bug in this binary"
	default:
		return string(source)
	}
}

// hooks is the user file's hook declarations as the configuration holds them.
// Zero when the user file was not read or set none.
func (f FileConfig) hooks() Hooks {
	h := Hooks{PreTool: f.PreToolHook, PostTool: f.PostToolHook, Stop: f.StopHook}
	if h.Any() {
		h.Tools = f.HookTools
		h.TimeoutSeconds = f.HookTimeoutSeconds
	}
	return h
}
