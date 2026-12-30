// Package harness holds what a harness configuration is, which model gets
// which one, and how a run resolves the arm it is about to be.
//
// It is the implementation of
// [docs/adr/0007-model-selection-and-harness-config-shape.md]: one binary
// serves every supported model, the model is chosen at run time from a flag or
// the repository's config file, and an unrecognised id is a startup usage error
// rather than a provider error on the first request.
//
// # What this package produces, and what it does not
//
// It returns a [Selection]: the resolved model id, the provider pin, the
// harness configuration and its hash. The engine loop writes those onto
// journal.SessionStarted. Nothing here imports internal/journal — packages
// return data, the engine journals (AGENTS.md, "Boundaries that must not be
// crossed") — and nothing here opens a file for writing, which is what lets
// ADR-0007 decision 4 hold: resolution happens before the journal exists, so a
// session that never started leaves no record behind.
//
// # Why a registry rather than a config file
//
// A harness configuration is a named, versioned value compiled into the binary
// (ADR-0007 decision 5). Users do not author one. The registry maps a model id
// to the configuration it gets by default and to that model's default provider
// pin, so adding a model is a row and a pull request rather than a silent
// default — the row is what forces "which harness configuration does this model
// get?" to be answered by a person.
//
// Slice 1 registers exactly one configuration and one model. That is the scope
// limit; the shape is not.
//
// # The hash
//
// [Config.Hash] is the comparison key for ADR-0005's paired method: two results
// may be pooled only when their hashes agree. A hash is worth exactly as much as
// its preimage is honest, so the preimage is written out field by field in
// hash.go, a test varies every field of [Config] by reflection and requires the
// hash to move, and [Config] may not contain a map — Go randomises map iteration
// order, and a hash that changes per process makes every A/B comparison silently
// fail to match.
package harness

import (
	"fmt"
	"slices"

	"github.com/leejianrong/kopicode/internal/provider"
)

// VerificationSource says where the verification command came from.
//
// It is in the hash preimage (ADR-0007 decision 6) because a run whose
// verification command was discovered from a Makefile is not the same arm as one
// where the repository named it: the two can run different commands on the same
// tree, and the difference belongs to the harness rather than to the model.
type VerificationSource string

const (
	// VerificationConfigured means .kopicode/config.toml named the command.
	VerificationConfigured VerificationSource = "configured"
	// VerificationDiscovered means the harness looked for one (a Makefile
	// target, `go test ./...`, `npm test`, `uv run pytest`) — docs/SLICE-1.md §5.
	VerificationDiscovered VerificationSource = "discovered"
)

// Verification is the verification policy half of a harness configuration.
type Verification struct {
	// Forced is whether a turn that modified files must run verification
	// before the engine may report success (docs/SLICE-1.md §5).
	Forced bool
	// Source is whether the command is configured or discovered.
	Source VerificationSource
}

// SeedPolicy says how the harness treats the provider's seed parameter.
//
// The *policy* is a harness property and is hashed; a per-run seed value drawn
// from the session's RNG would not be, because hashing it would give every run
// its own arm (ADR-0007 decision 6). [SeedFixed] is the case where the two
// coincide: the value is a constant of the configuration, so it is part of the
// configuration and is hashed with it.
type SeedPolicy string

const (
	// SeedUnseeded sends no seed.
	SeedUnseeded SeedPolicy = "unseeded"
	// SeedFixed sends [Sampling.Seed] on every request.
	SeedFixed SeedPolicy = "fixed"
)

// Sampling is the decoding configuration an arm requests.
//
// It lives inside the harness configuration rather than beside it because
// choosing temperature 0.2 for one model and 0.7 for another *is* per-model
// tuning, and a fourth axis that never varies independently of the third buys
// nothing (ADR-0007 decision 6). provider.Sampling is the per-request receipt of
// the same thing; [Config.RequestSampling] maps this onto it.
type Sampling struct {
	Temperature float64
	TopP        float64
	// MaxTokens caps one reply, not the session. The session's bound is
	// Config.TokenBudget.
	MaxTokens int
	// SeedPolicy says whether Seed is sent at all.
	SeedPolicy SeedPolicy
	// Seed is the fixed seed, meaningful only when SeedPolicy is SeedFixed.
	Seed int64
}

// Config is one harness configuration: a named, versioned value compiled into
// the binary (ADR-0007 decision 5).
//
// Every field is in the hash preimage. Adding one without adding it to
// [Config.Hash] fails TestHashCoversEveryConfigField, which walks this struct by
// reflection rather than against a hand-written list — a field silently outside
// the preimage is the failure that makes the hash unfalsifiable, and it is
// invisible in review.
//
// No field may be a map, and TestConfigHoldsNoMap enforces it. Go randomises map
// iteration order, so a preimage that ranged one would hash differently in every
// process and no two results would ever pool.
type Config struct {
	// Name is how --harness selects this configuration, and it is in the
	// preimage: two configurations that happen to hold identical values are
	// still two configurations, and a report naming one of them should not be
	// able to pool the other's results.
	Name string

	// Version is bumped when the meaning of a field changes rather than its
	// value. The hash would move anyway; the version is what a human reads.
	Version int

	// SystemPrompt is the prompt as sent, hashed by digest (ADR-0007 decision
	// 6). Editing it is a harness change and moves the hash, which is the
	// point: the prompt is a per-arm value, and results either side of an edit
	// are not comparable. [DefaultSystemPrompt] is what the shipped
	// configuration carries.
	SystemPrompt string

	// ToolSet is the tools presented to the model, in the order they are
	// presented — the order the system prompt's sections follow (KAN-843) and
	// the order [ToolCatalogue] renders in.
	//
	// This stays names only, and stays a duplicate of internal/tools' own
	// constants rather than an import of them, for the reason the package doc
	// comment gives: a configuration is a value, not a view onto another
	// package's registry. TestToolSetMatchesInternalTools (registry_test.go)
	// holds it to internal/tools by a test instead of an import.
	ToolSet []string

	// ToolCatalogue is the wire's tool-definition array (KAN-844): every
	// tool's name, one-clause description, and per-argument name, type,
	// required flag and one-clause description, in [ToolSet]'s order.
	//
	// ADR-0007 decision 6 puts "names, schemas, descriptions" in the preimage,
	// and until this field existed only the names did (see the note this
	// replaced, still readable in hash.go's history, and the still-narrower
	// note that used to sit here). This is the whole of what ADR-0007 asked
	// for, not a step towards it.
	//
	// It is a literal here rather than something computed by calling into
	// internal/engine, for the same reason [ToolSet] is a literal rather than
	// an import: internal/engine imports internal/harness
	// (internal/engine/selection.go), so the dependency cannot run the other
	// way, and a configuration that could only be built by calling into the
	// package that resolves it would not be a value ADR-0007 decision 5 can
	// hold up. internal/engine/toolcatalogue_test.go closes the loop the other
	// direction it can be closed: it renders the *real* engine catalogue —
	// engine.Catalogue(cfg.ToolSet), the same schemas engine.schemaOf derives
	// by reflection off the argument structs in catalogue.go, through
	// provider.RenderTools — and requires the result to equal this field
	// exactly. A description edited on one side and not the other fails there,
	// the same way TestSystemPromptDocumentsEveryToolArgument catches a prompt
	// and a struct tag disagreeing.
	//
	// No map anywhere in it: TestConfigHoldsNoMap walks the whole type graph
	// under Config, not just its direct fields, and provider.ToolParameters
	// renders JSON Schema's `properties` object from an ordered
	// []provider.ToolProperty for exactly this reason — see that type's doc
	// comment.
	ToolCatalogue []provider.ToolDefinition

	// AdvertiseNativeTools says whether [ToolCatalogue] is sent on the wire at
	// all as the request's native tool-definition array.
	//
	// This is the "arm variable" KAN-844's card names explicitly: SLICE-1 §3
	// has three tool-call extraction routes — native, fenced JSON, XML-tagged —
	// precisely because not every model reliably uses the native route, and
	// whether an arm *offers* that route in the first place is exactly the
	// kind of thing a second arm might vary deliberately, to measure whether
	// advertising it changes which route a model reaches for. A bool the loop
	// decided for itself would be a bound outside the hash, the same reason
	// MaxTurns and the rest live here and not as constants in internal/engine.
	//
	// true for the one configuration slice 1 registers: there is exactly one
	// arm today, so "always advertise" and "sometimes advertise" are not yet
	// different claims to have evidence about, and false would make this
	// card's whole point — that a rendered catalogue reaches the wire —
	// untestable by the one arm that exists. KAN-855 is what varies it.
	AdvertiseNativeTools bool

	// ParseRoutes is the tool-call extraction order this arm is willing to
	// accept a reply through, in parse.Route's wire spelling, first success
	// wins (docs/SLICE-1.md §3). It stays a duplicate of parse.Route's own
	// strings rather than an import of the type, for the reason [ToolSet]'s
	// own comment gives: a configuration is a value, and a []parse.Route field
	// would make internal/harness import internal/parse for a type this
	// package only ever round-trips through text.
	//
	// This is the accepting-side companion to [AdvertiseNativeTools]'s
	// telling side (KAN-855): whether the model is TOLD native tools exist
	// versus which routes the harness will ACCEPT when it answers. Until
	// KAN-855, this field was in the hash preimage and read by nothing —
	// internal/parse.Extract tried a fixed, unexported order with no
	// parameter, so an arm declaring a different ParseRoutes hashed
	// differently and behaved identically, which is the worse direction to be
	// wrong in: the hash claims a distinction the binary does not honour.
	// internal/engine.New now decodes this once per session, at the same
	// place it builds the tool catalogue, into the []parse.Route
	// [parse.NewRepairer] is actually built with — see decodeParseRoutes in
	// internal/engine/engine.go — and an entry that does not name a real
	// route (checked by [parse.Route.UnmarshalText]) or an empty list is a
	// startup [ErrConfig], not a silent fall-back to the package default: a
	// misconfigured arm must fail loudly rather than quietly running the
	// ordinary one under a different hash.
	ParseRoutes []string

	// RepairBudget is how many repair round trips a malformed call gets.
	RepairBudget int

	// MaxTurns is the loop's turn cap. ADR-0005 §6 caps a corpus task at 20.
	MaxTurns int

	// TokenBudget is the whole session's prompt+completion allowance, the
	// second half of the bounded loop (docs/SLICE-1.md build step 9).
	TokenBudget int

	// StallThreshold is how many times in a row the same thing may happen before
	// the loop tells the model it is stuck (KAN-1971): the same call with the
	// same result and nothing changed in between, or edits to one file that keep
	// failing. 0 turns the detector off, which is every registered arm and so
	// every benchmark number; the REPL defaults it to [DefaultStallThreshold].
	// It changes what the model is told, so it is in the hash, and only when it
	// is set, so no existing arm's hash moves.
	StallThreshold int

	// OutputCap is how many bytes of a run_shell or grep result the model is shown
	// before the middle is left out (KOP-179, ADR-0033). 0 shows everything, which
	// is every registered arm and so every benchmark number; the REPL defaults it
	// to [DefaultOutputCap]. The journal always holds the whole output. It changes
	// what the model sees, so it is in the hash, and only when set, so no existing
	// arm's hash moves.
	OutputCap int

	// LeftoverNote makes the engine tell the model, after a passing verification,
	// that a name its own edits removed is still in the tree (ADR-0039). False is
	// off, and in the hash only when set.
	LeftoverNote bool

	// CacheControl makes the request carry an ephemeral cache marker on the
	// first system message and the last user or assistant message (KOP-251), for
	// a route that caches only on an explicit marker. False is off, and in the
	// hash only when set. It is not set on any registered model: the pinned
	// qwen/parasail route caches implicitly and ignores it (KOP-181).
	CacheControl bool

	// Effort is the reasoning effort asked of a provider that has one, "low",
	// "medium" or "high" (KOP-255). Empty is the model's own default, and in the
	// hash only when set. A custom provider URL is sent nothing and the run says so.
	Effort string

	// TurnWarning is the turns-left count at which the model is told how many
	// turns remain for the prompt, and again at one (ADR-0034, KOP-259). 0 is off,
	// and in the hash only when set.
	TurnWarning int

	// ReminderEvery is how many turns apart a reminder of the task is appended
	// to a tool result, and one follows a verification the tree failed (ADR-0034).
	// 0 is off, and in the hash only when set.
	ReminderEvery int

	// MCP are the external MCP servers the user declared in mcp.json (ADR-0046),
	// read by the REPL only. Empty is none, and in the hash only when set.
	MCP []MCPServer

	// EditAftercare makes the engine tell the model, on an applied edit's result,
	// that the edit left a line that can never run (ADR-0040). False is off, and in
	// the hash only when set. Detection and the journal field do not depend on it.
	EditAftercare bool

	// Todo offers the model the flat todo tool (ADR-0034 decision 4, KOP-257): one
	// call replaces the whole list. False is off, and in the hash only when set.
	Todo bool

	// VerifyChangedOnly makes the engine run forced verification only after a turn
	// whose mutating calls changed the tree (ADR-0042). False is today's rule: any
	// turn that ran a mutating tool, a shell included, is verified. In the hash only
	// when set.
	VerifyChangedOnly bool

	// Hooks are the commands a person has asked to run around tool calls and
	// at a stop (ADR-0036). The zero value is no hooks, which is every
	// registered arm and so every benchmark number. They change what the
	// session does, so they are in the hash, and only when set, so no existing
	// arm's hash moves. Only the REPL fills them, from the user config.
	Hooks Hooks

	// Verification is the forced-verification policy.
	Verification Verification

	// Sampling is the decoding configuration.
	Sampling Sampling
}

// RequestSampling maps the configuration's sampling onto the wire form.
//
// The seed is sent only under [SeedFixed]. A caller cannot supply a per-run seed
// through this method on purpose: a seed drawn per run is not part of the arm,
// and a harness that let one in here would have to decide whether to hash it.
func (c Config) RequestSampling() provider.Sampling {
	s := provider.Sampling{
		Temperature: c.Sampling.Temperature,
		TopP:        c.Sampling.TopP,
		MaxTokens:   c.Sampling.MaxTokens,
	}
	if c.Sampling.SeedPolicy == SeedFixed {
		seed := c.Sampling.Seed
		s.Seed = &seed
	}
	return s
}

// String names the configuration and its version, for a diagnostic line.
func (c Config) String() string { return fmt.Sprintf("%s/v%d", c.Name, c.Version) }

// DefaultConfigName is the configuration slice 1 registered, and the one
// every model got by default until KAN-942 gave minimax/minimax-m2 its own
// (see [MinimaxM2ConfigName]).
//
// The `--harness` flag having a single legal value looked like scaffolding
// while this was the only row; it was not, because the flag — not a second
// build — is what makes a paired A/B two invocations of one binary instead of
// two artifacts (ADR-0007 §Consequences). [MinimaxM2ConfigName] is the first
// configuration that actually exercises the flag with more than one legal
// answer.
const DefaultConfigName = "default"

// MinimaxM2ConfigName is minimax/minimax-m2's own harness configuration
// (KAN-942).
//
// ADR-0007 decision 5 lets a registry row claim a harness configuration only
// for a reason; registry.go's minimax/minimax-m2 row said, until this landed,
// that "nothing observed while choosing [its] pin gave a concrete reason the
// existing configuration is wrong for [it]". docs/provider-pin.md's
// §minimax/minimax-m2 supplies exactly that reason now: of the endpoints
// observed for this model on 2026-08-18, the one this project pinned
// (Minimax's own first-party endpoint, `fp8`) does not list `seed` in its
// `supported_parameters` — recorded there as "the honest limitation", not
// worked around by quietly picking a seed-supporting alternative instead.
//
// [defaultHarnessConfig]'s own [Sampling] doc comment ties [SeedFixed] to a
// concrete claim about the endpoint it is sent to — sampling temperature 0 and
// a fixed seed "remove every source of run-to-run variance the pinned
// endpoint lets the harness control", cashed out there as "Parasail honours
// seed". That claim holds for qwen/qwen3-coder-next and does not hold for
// minimax/minimax-m2: sending a seed to an endpoint whose declared parameters
// do not include one does not make the session more deterministic, it makes
// the harness assert a control over the request that the pinned endpoint
// cannot exercise. Every prior row mapped to [DefaultConfigName] because no
// row had a reason not to; this row is the first with one.
//
// So this configuration is [defaultHarnessConfig]'s value in every field
// except one: [Sampling.SeedPolicy] is [SeedUnseeded] rather than
// [SeedFixed], and [Sampling.Seed] carries no value because it is meaningless
// under that policy ([Config.RequestSampling] never sends it when unseeded).
// [minimaxM2Config] builds it by copying the default and changing exactly
// that field, which is deliberate: the system prompt, tool set, tool
// catalogue, parse route order, turn and token budgets, verification policy,
// and every other sampling field are untouched, because inventing a second
// difference with no observed reason behind it would make the eventual paired
// A/B (KAN-943/944) noisier rather than more informative — two arms differing
// on more than one axis attribute to the combination and to neither axis
// alone (ADR-0007 §Consequences).
const MinimaxM2ConfigName = "minimax-m2-v1"

// NaiveV1ConfigName is a deliberately naive baseline configuration (KAN-1012,
// KAN-1013), registered so a paired A/B can hold the model and provider pin
// fixed and vary the harness itself — the comparison none of this project's
// prior A/Bs actually ran, since epic 117 and KAN-999 both varied the model
// instead. Reachable only by naming it explicitly (`--harness naive-v1`); no
// registry.go row defaults to it, per ADR-0007 decision 2's ordinary override
// path.
//
// [naiveV1Config] differs from [defaultHarnessConfig] in exactly three
// independent fields, plus a system prompt that is a required consequence of
// two of them rather than a fourth independent choice — see that function's
// doc comment for the full argument, field by field. Per ADR-0007 decision
// 6/7, a paired result between [DefaultConfigName] and this configuration
// attributes to that whole bundle, never to one field alone: say so in any
// report built from it.
const NaiveV1ConfigName = "naive-v1"

// NaiveV2ConfigName is a single-field probe against [defaultHarnessConfig]
// (KAN-1019, KAN-1022), registered to answer a question [NaiveV1ConfigName]'s
// three-field bundle cannot: which one of its changed fields actually drives
// that arm's result. Per ADR-0007 decision 6/7, a three-way difference
// attributes to the whole bundle, never to one field — this configuration
// exists to isolate the field [NaiveV1ConfigName]'s own paired-A/B writeup
// (docs/paired-ab-qwen-default-vs-naive-v1.md) traced most directly to its
// one discordant task and its turn-cap-rate gap: [Verification.Forced].
//
// [naiveV2Config] differs from [defaultHarnessConfig] in exactly one
// independent field — Verification.Forced — plus the system prompt, which is
// a required honest consequence of that one field and not a second axis, for
// the identical reason [naiveV1Config]'s own doc comment already gives.
// [Config.RepairBudget] and [Config.ParseRoutes] stay at their default
// values, deliberately: those are the other two fields naive-v1 changed, and
// leaving them alone is what makes a result on this configuration
// attributable to forced verification alone rather than to some new bundle of
// two changes instead of three.
//
// Reachable only by naming it explicitly (`--harness naive-verify-only`); no
// registry.go row defaults to it, the same override path [NaiveV1ConfigName]
// uses.
const NaiveV2ConfigName = "naive-verify-only"

// NaiveToolsetConfigName is a single-field probe against
// [defaultHarnessConfig] on the tool-set axis (KAN-1020, KAN-1023),
// deliberately deferred by [NaiveV1ConfigName]'s design (KAN-1012) to keep
// that first run's axis count down. It offers [Config.ToolSet] with
// "edit_file" removed — [Config.ToolCatalogue] loses the matching entry, held
// to that by internal/engine's TestHarnessToolCatalogueMatchesEngineCatalogue
// — leaving `edit_file_fuzzy` as the only edit tool. AGENTS.md's boundary
// still holds: no new, unsafe edit path is invented, since `edit_file_fuzzy`
// already exists and every use already marks the session `unattributed` by
// design (ADR-0006 §3).
//
// [naiveToolsetConfig] differs from [defaultHarnessConfig] in exactly one
// independent axis — ToolSet/ToolCatalogue losing edit_file — plus the
// system prompt that is its required consequence; see
// [NaiveToolsetSystemPrompt]'s own doc comment for the field-by-field
// argument. [Config.RepairBudget], [Config.ParseRoutes] and
// [Verification.Forced] all stay at default's values, the same discipline
// [naiveV2Config] uses to keep this probe on one axis rather than compounding
// with the axes [NaiveV1ConfigName] and [NaiveV2ConfigName] already probe.
//
// Reachable only by naming it explicitly (`--harness naive-fuzzy-edit-only`);
// no registry.go row defaults to it.
const NaiveToolsetConfigName = "naive-fuzzy-edit-only"

// defaultHarnessConfig is the value registered under [DefaultConfigName].
//
// It is a named value and not just an entry inline in [configs] so that
// [minimaxM2Config] has a real [Config] to start its copy from — the two
// configurations are meant to differ in exactly one field, and building the
// second from the first is what makes that structurally true rather than a
// claim two independent literals could quietly drift out of.
var defaultHarnessConfig = Config{
	Name:    DefaultConfigName,
	Version: 1,

	// prompt_default.md, compiled in. Landing it moved this
	// configuration's hash away from the empty-prompt one every earlier
	// build wrote, and TestDefaultConfigHashIsStable's literal moved with
	// it — see the note there. PreimageVersion did not: the encoding is
	// unchanged, only the value.
	SystemPrompt: DefaultSystemPrompt,

	// The tool set of docs/SLICE-1.md build steps 5 and 6, in the order
	// the model is shown them: read before write, edit before its fuzzy
	// fallback. The names are internal/tools' constants, repeated here
	// rather than imported so that a configuration is a value and not a
	// view onto another package's registry — see hash.go on why this is
	// held to internal/tools by a test instead.
	//
	// "ask" is last, added by docs/adr/0009-ask-tool-contract.md decision 5
	// (KAN-946): it is meant to be the model's last resort, and the ordering
	// says so a second time — a model reads ToolSet's own order as the order
	// it is offered its options in (KAN-843). Turning ask on here, for this
	// registered configuration, rather than leaving it implemented-but-dormant,
	// is this card's own decision and is argued in its PR description: a tool
	// nobody's config advertises would be unwired in every sense that matters
	// to "implement and wire" the card's title asks for.
	ToolSet: []string{
		"read_file",
		"list_dir",
		"grep",
		"write_file",
		"edit_file",
		"edit_file_fuzzy",
		"delete_file",
		"run_shell",
		"ask",
	},

	// The wire's tool-definition catalogue (KAN-844), in ToolSet's
	// order. Every name, description and argument here is a literal
	// copy of what internal/engine/catalogue.go's argument structs
	// declare in their `json`, `kopicode` and `kopicode_desc` tags —
	// duplicated for the reason ToolSet's own note gives, and held
	// equal to the source by internal/engine/toolcatalogue_test.go
	// rather than by trust.
	ToolCatalogue: []provider.ToolDefinition{
		{Type: "function", Function: provider.ToolFunction{
			Name:        "read_file",
			Description: "Read a text file from the repository, returning each line with an anchor you can later edit by.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the file's path, relative to the repository root"},
					{Name: "offset", Type: "integer", Description: "1-based line number to start returning from; 0 or omitted means the beginning of the file"},
					{Name: "limit", Type: "integer", Description: "maximum number of lines to return; 0 or omitted uses the tool's per-call maximum"},
				},
				Required: []string{"path"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "list_dir",
			Description: "List a directory's entries, optionally recursively and filtered by a glob pattern.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the directory's path, relative to the repository root; empty means the repository root"},
					{Name: "recursive", Type: "boolean", Description: "when true, also list nested directories, skipping .git and .kopicode"},
					{Name: "pattern", Type: "string", Description: "a glob matched against an entry's file name, or its whole relative path when the pattern contains a slash"},
				},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "grep",
			Description: "Search text files for a regular expression, returning matching lines with their file and line number.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "pattern", Type: "string", Description: "the RE2 regular expression to search for; no backreferences or lookahead"},
					{Name: "path", Type: "string", Description: "the file or directory to search, relative to the repository root; empty means the whole repository"},
					{Name: "include", Type: "string", Description: "a glob restricting which file names are searched"},
					{Name: "ignore_case", Type: "boolean", Description: "when true, match case-insensitively"},
				},
				Required: []string{"pattern"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "write_file",
			Description: "Create a file or replace its entire contents, creating parent directories as needed.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the file's path, relative to the repository root"},
					{Name: "content", Type: "string", Description: "the file's complete new contents, replacing anything already there"},
				},
				Required: []string{"path", "content"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "edit_file",
			Description: "Replace one anchored region of a file with new text, using anchors printed by a prior read_file call.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the file's path, relative to the repository root"},
					{Name: "anchor_start", Type: "string", Description: "the anchor of the region's first line, printed by a prior read_file call"},
					{Name: "anchor_end", Type: "string", Description: "the anchor of the region's last line, printed by a prior read_file call; the same anchor twice replaces one line"},
					{Name: "new_text", Type: "string", Description: "the replacement text for the anchored region; empty deletes it"},
				},
				Required: []string{"path", "anchor_start", "anchor_end", "new_text"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "edit_file_fuzzy",
			Description: "Replace text matched by similarity when no anchor is available; refuses an ambiguous or too-weak match. Prefer edit_file.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the file's path, relative to the repository root"},
					{Name: "before", Type: "string", Description: "text believed to be in the file, matched by similarity with whitespace normalised"},
					{Name: "after", Type: "string", Description: "the replacement text for whatever before matched"},
				},
				Required: []string{"path", "before", "after"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "delete_file",
			Description: "Delete a file.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "path", Type: "string", Description: "the file's path, relative to the repository root"},
				},
				Required: []string{"path"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name:        "run_shell",
			Description: "Run a command line through the platform shell and return its combined output and exit status.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "command", Type: "string", Description: "the command line to run, interpreted by the platform shell"},
					{Name: "dir", Type: "string", Description: "the working directory, relative to the repository root; empty means the repository root"},
					{Name: "timeout_seconds", Type: "integer", Description: "how many seconds to allow the command to run; 0 or omitted uses the tool's default of 120"},
				},
				Required: []string{"command"},
			},
		}},
		{Type: "function", Function: provider.ToolFunction{
			Name: "ask",
			Description: "Ask the human a clarifying question when the repository cannot answer it, and receive their " +
				"reply as this call's result. Use sparingly — read and grep first; most ambiguity is " +
				"resolved by looking, not by asking.",
			Parameters: provider.ToolParameters{
				Properties: []provider.ToolProperty{
					{Name: "question", Type: "string", Description: "the single question to put to the human, phrased so it can be answered in one reply"},
					{Name: "context", Type: "string", Description: "what you have already tried or found and why you are stuck; shown to the human alongside the question so they do not have to read the whole session to answer it"},
				},
				Required: []string{"question"},
			},
		}},
	},

	// One arm exists; it advertises the native route. See
	// AdvertiseNativeTools's own doc comment for why this is a
	// configuration value and not a constant.
	AdvertiseNativeTools: true,

	// parse's own order, first success wins (docs/SLICE-1.md §3).
	ParseRoutes:  []string{"native", "fenced_json", "xml_tag"},
	RepairBudget: 2,

	// ADR-0005 §6 caps a corpus task at 20 turns, and internal/corpus
	// carries the same number per task.
	MaxTurns: 20,

	// An estimate, and labelled one. docs/provider-pin.md's "$2 per corpus
	// run" implies roughly 1.6M prompt tokens per task at the pinned
	// endpoint's prices; 2M is just above that, so the budget stops a
	// runaway loop without cutting short a session the cost model already
	// expects. The first real bench run's reported usage replaces it, and
	// replacing it moves the hash — which is correct, because a different
	// budget is a different arm.
	TokenBudget: 2_000_000,

	Verification: Verification{
		Forced: true,
		// The registered default is discovery. [Resolve] amends it to
		// [VerificationConfigured] for a repository whose
		// .kopicode/config.toml names a `verify` command, which moves the
		// hash — see the note there, and docs/SLICE-1.md §5.
		Source: VerificationDiscovered,
	},

	Sampling: Sampling{
		// Zero temperature and a fixed seed remove every source of
		// run-to-run variance the pinned endpoint lets the harness control
		// (docs/provider-pin.md: Parasail honours `seed`). ADR-0005's
		// paired design wants exactly that. The seed's value is arbitrary;
		// what matters is that it is fixed, recorded, and hashed.
		//
		// [MinimaxM2ConfigName] is the configuration that does not carry
		// this forward unchanged — see [minimaxM2Config] and that name's
		// own doc comment for why sending this same fixed seed to
		// minimax/minimax-m2's pinned endpoint would assert a control the
		// endpoint cannot exercise.
		Temperature: 0,
		TopP:        1,
		MaxTokens:   8192,
		SeedPolicy:  SeedFixed,
		Seed:        1,
	},
}

// minimaxM2Config returns [MinimaxM2ConfigName]'s configuration: a copy of
// base with only the sampling seed policy changed, per that name's own doc
// comment.
//
// base is a parameter rather than a closed-over reference to
// [defaultHarnessConfig] so a test can drive this function against an
// arbitrary starting configuration and check that the diff really is the one
// field the doc comment claims — see TestMinimaxM2ConfigOnlyChangesSeedPolicy.
func minimaxM2Config(base Config) Config {
	cfg := base
	cfg.Name = MinimaxM2ConfigName
	cfg.Version = 1
	cfg.Sampling.SeedPolicy = SeedUnseeded
	// The zero value. Config.RequestSampling never reads Seed except under
	// SeedFixed, but a stray nonzero value sitting unused here would read as
	// a seed nobody meant to send.
	cfg.Sampling.Seed = 0
	return cfg
}

// naiveV1Config returns [NaiveV1ConfigName]'s configuration: a copy of base
// with forced verification off, the repair budget zeroed, parse-route
// tolerance narrowed to native calls only, and a new, shorter system prompt
// that reflects those three changes honestly — see [NaiveV1ConfigName]'s doc
// comment for the field-by-field argument (KAN-1012's design record).
//
// base is a parameter for the same reason [minimaxM2Config] takes one: it
// lets a test drive this function against an arbitrary starting
// configuration and check the diff is exactly the fields claimed, rather
// than trusting two long literals compared by eye.
func naiveV1Config(base Config) Config {
	cfg := base
	cfg.Name = NaiveV1ConfigName
	cfg.Version = 1
	cfg.SystemPrompt = NaiveSystemPrompt
	cfg.ParseRoutes = []string{"native"}
	cfg.RepairBudget = 0
	cfg.Verification.Forced = false
	return cfg
}

// naiveV2Config returns [NaiveV2ConfigName]'s configuration: a copy of base
// with forced verification off and the prompt that is its required
// consequence — see [NaiveV2ConfigName]'s own doc comment for why this is one
// independent field, not [naiveV1Config]'s three.
//
// base is a parameter for the same reason [naiveV1Config] takes one: it lets
// a test drive this function against an arbitrary starting configuration and
// check the diff is exactly the field claimed, rather than trusting two long
// literals compared by eye.
func naiveV2Config(base Config) Config {
	cfg := base
	cfg.Name = NaiveV2ConfigName
	cfg.Version = 1
	cfg.SystemPrompt = NaiveVerifyOnlySystemPrompt
	cfg.Verification.Forced = false
	return cfg
}

// naiveToolsetConfig returns [NaiveToolsetConfigName]'s configuration: a copy
// of base with "edit_file" removed from ToolSet and ToolCatalogue, and the
// prompt that is that removal's required consequence — see
// [NaiveToolsetConfigName]'s own doc comment for the argument.
//
// base is a parameter for the same reason [naiveV1Config] and [naiveV2Config]
// take one: it lets a test drive this function against an arbitrary starting
// configuration and check the diff is exactly the fields claimed.
func naiveToolsetConfig(base Config) Config {
	cfg := base
	cfg.Name = NaiveToolsetConfigName
	cfg.Version = 1
	cfg.SystemPrompt = NaiveToolsetSystemPrompt

	cfg.ToolSet = slices.DeleteFunc(slices.Clone(base.ToolSet), func(name string) bool {
		return name == "edit_file"
	})
	cfg.ToolCatalogue = slices.DeleteFunc(slices.Clone(base.ToolCatalogue), func(def provider.ToolDefinition) bool {
		return def.Function.Name == "edit_file"
	})

	return cfg
}

// configs is every harness configuration compiled into this binary, by name.
//
// A map is fine here and is not in tension with the no-map rule on [Config]:
// nothing iterates it to produce a hash. [ConfigNames] sorts what it lists, so
// no output path depends on its order either.
var configs = map[string]Config{
	DefaultConfigName:      defaultHarnessConfig,
	MinimaxM2ConfigName:    minimaxM2Config(defaultHarnessConfig),
	NaiveV1ConfigName:      naiveV1Config(defaultHarnessConfig),
	NaiveV2ConfigName:      naiveV2Config(defaultHarnessConfig),
	NaiveToolsetConfigName: naiveToolsetConfig(defaultHarnessConfig),
}

// Hooks are the user's hook commands (ADR-0036 decisions 1 and 2). Each command
// is an argv, never a shell string, and nil means that hook point is not used.
type Hooks struct {
	// PreTool runs before a tool call and can only deny it.
	PreTool []string
	// PostTool runs after a call that changed the tree.
	PostTool []string
	// Stop runs when the model finishes without a tool call, after forced
	// verification, and a failure refuses the stop.
	Stop []string
	// Tools are the tool names PreTool and PostTool apply to. Empty means every
	// tool.
	Tools []string
	// TimeoutSeconds bounds each hook command, 1 to [MaxHookTimeoutSeconds].
	// Zero means unset, which is the engine's default of 30 seconds.
	TimeoutSeconds int
}

// Any reports whether a hook command is set. Tools alone does nothing.
func (h Hooks) Any() bool {
	return len(h.PreTool) > 0 || len(h.PostTool) > 0 || len(h.Stop) > 0
}

// ValidateEffort says whether v is a reasoning effort this harness passes on:
// "low", "medium" or "high" (KOP-255). Other levels some providers offer are
// not accepted until one has been checked against a live route.
func ValidateEffort(v string) error {
	switch v {
	case "low", "medium", "high":
		return nil
	}
	return fmt.Errorf("want low, medium or high")
}

// effortNotes is the startup note for a reasoning effort the chosen route will
// not receive. A custom endpoint is sent nothing because its server is unknown.
func effortNotes(effort, providerURL, providerName string) []string {
	switch {
	case effort == "":
		return nil
	case providerURL != "":
		return []string{"kopicode: --effort " + effort + " is not sent to a custom provider URL; the endpoint's own default applies"}
	case providerName == ProviderAnthropic:
		return []string{"kopicode: --effort " + effort + " is not sent to the anthropic provider; the model's own default applies"}
	}
	return nil
}
