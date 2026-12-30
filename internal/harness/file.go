package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ConfigDirName is the per-repository directory kopicode keeps its state in. It
// is excluded through .git/info/exclude and never through .gitignore (AGENTS.md,
// "Never touch the user's git state").
const ConfigDirName = ".kopicode"

// ConfigFileName is the repository's configuration file, the middle rung of
// ADR-0007 decision 2's precedence chain.
const ConfigFileName = "config.toml"

// FileConfig is the part of .kopicode/config.toml this package reads.
//
// It is not the whole file. This reader passes over every key it does not own
// rather than refusing them — a config file is shared, and a reader that
// rejected a neighbour's key would make adding one a breaking change.
type FileConfig struct {
	// MCP are the user's declared MCP servers (ADR-0046), read from mcp.json by
	// Resolve when the user config is read. Never set from a repository.
	MCP []MCPServer
	// Path is the file the values came from, or "" when no file was found.
	// Nothing else distinguishes "absent" from "present and empty", and the
	// two want different words in a diagnostic.
	Path string
	// Model is the `model` key, or "" when unset.
	Model string
	// Harness is the `harness` key, or "" when unset.
	Harness string
	// HarnessConfig is the `harness_config` key: a path to a declared
	// harness-config file (ADR-0010), or "" when unset. It is the same harness
	// axis Harness names, expressed a different way, so a file that sets both is
	// a usage error — decided in [Resolve], not here, because this reader only
	// reads keys and does not adjudicate the axis. A relative path resolves
	// against this config file's own directory.
	HarnessConfig string
	// Verify is the `verify` key: the forced-verification command this
	// repository names for itself (docs/SLICE-1.md §5). Nil when unset, which is
	// what lets internal/verify's discovery answer instead.
	//
	// It is an array of strings — `verify = ["make", "test"]` — and never a
	// shell string, because journal.VerificationRun records argv. A shell string
	// would have to be re-split on replay by a splitter that is not the shell
	// that ran it, and the two disagree the first time a path holds a space.
	Verify []string

	// AutoNeverAllow is the `auto_never_allow` key: extra never-allow entries for
	// auto mode, each "command [token ...]" (ADR-0017). Honoured in both the
	// project and the user file, and additive: a file can only lengthen the list.
	AutoNeverAllow []string
	// DefaultMode is the `default_mode` key, "default" or "auto". User file only
	// (ADR-0024): a repository must not be able to turn off the prompts for
	// everyone who clones it.
	DefaultMode string
	// SkillsPaths is the `skills_paths` key: extra directories to read skills
	// from. User file only, for the same reason.
	SkillsPaths []string
	// PreToolHook, PostToolHook and StopHook are the hook commands (ADR-0036),
	// each an argv and never a shell string, for the reason Verify is one. User
	// file only: a checked-in command would run on every contributor's machine.
	PreToolHook  []string
	PostToolHook []string
	StopHook     []string
	// HookTools is the `hook_tools` key: the tool names the two tool hooks apply
	// to. Nil means every tool. User file only, with the hooks.
	HookTools []string
	// HookTimeoutSeconds is the `hook_timeout_seconds` key: how long a hook
	// command may run, 1 to [MaxHookTimeoutSeconds]. Zero means unset, which is
	// the engine's default. User file only, with the hooks.
	HookTimeoutSeconds int
	// ProviderURL is the `provider_url` key: a custom provider endpoint
	// (ADR-0027). User file only: a repository must not choose where its
	// visitors' source code and prompts are sent.
	ProviderURL string
	// Provider is the `provider` key: a provider family other than OpenRouter
	// (ADR-0035), `codex` for a ChatGPT subscription. User file only, for the
	// same reason as provider_url.
	Provider string
}

// LoadFileConfig finds and reads the repository's config file, starting at dir
// and walking upwards.
//
// The walk stops at the first directory holding a .git entry, that directory
// included: a repository's configuration is the repository's, and a session run
// from a checkout nested inside another project must not silently inherit the
// outer project's model. It also stops at the filesystem root, which is what
// happens outside a repository entirely.
//
// A missing file is not an error. It is the ordinary case — most repositories
// will never have one — and it resolves to the built-in default.
func LoadFileConfig(dir string) (FileConfig, error) {
	path, data, ok, err := findUpward(dir, filepath.Join(ConfigDirName, ConfigFileName))
	if err != nil {
		return FileConfig{}, err
	}
	if !ok {
		return FileConfig{}, nil
	}
	return parseFileConfig(path, string(data), false)
}

// AgentsFileName is the repository's own project-instructions file
// (KAN-1024): AGENTS.md, at the repository root, read the same way
// LoadFileConfig reads .kopicode/config.toml.
const AgentsFileName = "AGENTS.md"

// AgentsFile is a repository's own AGENTS.md, found by [LoadAgentsFile].
type AgentsFile struct {
	// Path is the file that was read.
	Path string
	// Content is the file's content, verbatim.
	Content string
}

// LoadAgentsFile finds and reads the repository's AGENTS.md, starting at dir
// and walking upwards — the identical boundary [LoadFileConfig] uses (the
// first directory holding a .git entry, inclusive, or the filesystem root).
//
// ok is false when no file was found, which is the ordinary case: most
// repositories will never have one. A file that exists and cannot be read is
// not "absent" — the same rule LoadFileConfig enforces for the config file —
// so that case is a non-nil error rather than a silent skip.
func LoadAgentsFile(dir string) (AgentsFile, bool, error) {
	path, data, ok, err := findUpward(dir, AgentsFileName)
	if err != nil {
		return AgentsFile{}, false, err
	}
	if !ok {
		return AgentsFile{}, false, nil
	}
	return AgentsFile{Path: path, Content: string(data)}, true, nil
}

// AgentsCapBytes is the most project-instruction text one session loads
// (ADR-0032 decision 4). It matches Codex CLI's published figure, and is a
// constant rather than a config key until someone needs another value.
const AgentsCapBytes = 32 << 10

// LoadAgentsChain reads every AGENTS.md from the repository root down to dir,
// one per directory, and returns them root first, so the nearest, the most
// specific, is last (ADR-0032 decisions 1 and 2).
//
// The root is the first directory holding a .git entry going upward, the same
// boundary [LoadFileConfig] and [LoadAgentsFile] use, so nothing above the
// repository is read. Outside a repository the walk runs to the filesystem root
// as those two do. A repository with a single AGENTS.md yields exactly the file
// [LoadAgentsFile] would have found.
//
// An AGENTS.md that exists and cannot be read is an error, never a skip.
func LoadAgentsChain(dir string) ([]AgentsFile, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("harness: resolving %s: %w", dir, err)
	}
	var chain []AgentsFile
	for {
		candidate := filepath.Join(dir, AgentsFileName)
		data, readErr := os.ReadFile(candidate)
		switch {
		case readErr == nil:
			chain = append(chain, AgentsFile{Path: candidate, Content: string(data)})
		case !os.IsNotExist(readErr):
			return nil, fmt.Errorf("harness: reading %s: %w", candidate, readErr)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, ".git")); statErr == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// FitWithinCap says which of a load-ordered list of files (furthest first,
// nearest last) a cap of capBytes keeps: the furthest are dropped whole until
// the rest fit (ADR-0032 decision 4). A file is never cut in the middle, and the
// last, the nearest, is always kept even when it alone exceeds the cap, since
// the instruction is the person's own and clipping it would hide a rule.
func FitWithinCap(sizes []int, capBytes int) []bool {
	keep := make([]bool, len(sizes))
	total := 0
	for i, n := range sizes {
		keep[i] = true
		total += n
	}
	for i := 0; i < len(sizes)-1 && total > capBytes; i++ {
		keep[i] = false
		total -= sizes[i]
	}
	return keep
}

// findUpward looks for relPath in dir, then in each parent directory in turn,
// stopping at the first directory holding a .git entry (that directory
// included) or at the filesystem root — the boundary [LoadFileConfig] and
// [LoadAgentsFile] share, extracted here so the walk itself exists exactly
// once.
//
// ok is false when the walk reached a boundary with nothing to read. A file
// that exists and cannot be read is reported as a non-nil error rather than
// as absent, because the two callers of this function both attach that same
// meaning to "exists but unreadable": treating it as absent would silently
// fall back to a default the repository never asked for.
func findUpward(dir, relPath string) (path string, content []byte, ok bool, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", nil, false, fmt.Errorf("harness: resolving %s: %w", dir, err)
	}

	for {
		candidate := filepath.Join(dir, relPath)
		data, readErr := os.ReadFile(candidate)
		switch {
		case readErr == nil:
			return candidate, data, true, nil
		case !os.IsNotExist(readErr):
			return "", nil, false, fmt.Errorf("harness: reading %s: %w", candidate, readErr)
		}

		// A repository boundary ends the walk, after this directory has been
		// looked in. .git is a directory in a normal checkout and a file in a
		// linked worktree, so this tests for existence rather than for a kind.
		if _, statErr := os.Lstat(filepath.Join(dir, ".git")); statErr == nil {
			return "", nil, false, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil, false, nil
		}
		dir = parent
	}
}

// parseFileConfig reads the flat top-level keys of a TOML file.
//
// # Why this is not a TOML library
//
// Dependencies stay near-zero here, and ADR-0007 decision 2 chose a flat key —
// `model = "..."` — over a `[model]` table precisely because it is the smaller
// addition. What that leaves to read is a line of the form `key = "value"`, and
// a whole TOML implementation to read it would be a dependency justified by
// syntax nobody uses.
//
// # What it accepts, and what it refuses
//
// Comments, blank lines, and top-level `key = value` pairs. A `[table]` header
// ends the scan: keys below one are not top-level keys, and reading them as
// though they were is how `model` inside `[experiment]` would silently become
// the session's model.
//
// Values are interpreted only for the keys this reader owns, and only as basic
// or literal strings. Everything else is skipped without being parsed — see
// [FileConfig].
//
// Anything it cannot make sense of is an error naming the file and the line,
// never a silent skip. That direction is deliberate: this file decides which
// model runs, and a misread key means a session attributed to the wrong arm.
// Refusing to start says so; guessing does not.
func parseFileConfig(path, content string, user bool) (FileConfig, error) {
	cfg := FileConfig{Path: path}
	seen := map[string]bool{}
	content = strings.TrimPrefix(content, "\xef\xbb\xbf") // an editor's byte-order mark is not a key

	for i, raw := range strings.Split(content, "\n") {
		lineNo := i + 1
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))

		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// A table header. Everything after it belongs to that table.
			return cfg, nil
		}

		key, rest, ok := strings.Cut(line, "=")
		if !ok {
			return FileConfig{}, usagef("%s:%d: not a key = value line, a comment, or a table header: %q",
				path, lineNo, line)
		}
		key = strings.TrimSpace(key)
		if !bareKey(key) {
			return FileConfig{}, usagef("%s:%d: %q is not a bare key; kopicode reads flat keys only "+
				"(docs/adr/0007-model-selection-and-harness-config-shape.md decision 2)",
				path, lineNo, key)
		}
		if seen[key] {
			return FileConfig{}, usagef("%s:%d: %q is set twice; which one wins is not something this "+
				"reader is willing to decide for you", path, lineNo, key)
		}
		seen[key] = true

		if near := nearestKey(key); near != "" {
			return FileConfig{}, usagef("%s:%d: unknown key %q; did you mean %q? (kopicode reads %s, and ignores no key that looks like one of them)",
				path, lineNo, key, near, strings.Join(knownKeys, ", "))
		}
		if err := checkScope(key, user); err != nil {
			return FileConfig{}, usagef("%s:%d: %s", path, lineNo, err)
		}

		if key == "auto_never_allow" || key == "skills_paths" {
			list, err := parseStringList(strings.TrimSpace(rest))
			if err != nil {
				return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
			}
			if key == "auto_never_allow" {
				for _, e := range list {
					if strings.TrimSpace(e) == "" {
						return FileConfig{}, usagef("%s:%d: auto_never_allow holds an empty entry; an entry is a command name and optional tokens, such as \"terraform apply\"", path, lineNo)
					}
				}
				cfg.AutoNeverAllow = list
			} else {
				cfg.SkillsPaths = list
			}
			continue
		}

		if key == "verify" {
			argv, err := parseStringArray(strings.TrimSpace(rest))
			if err != nil {
				return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
			}
			cfg.Verify = argv
			continue
		}

		if key == "pre_tool_hook" || key == "post_tool_hook" || key == "stop_hook" {
			argv, err := parseStringArray(strings.TrimSpace(rest))
			if err != nil {
				return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
			}
			if strings.TrimSpace(argv[0]) == "" {
				return FileConfig{}, usagef("%s:%d: %s names no program; the first element is the command to run", path, lineNo, key)
			}
			switch key {
			case "pre_tool_hook":
				cfg.PreToolHook = argv
			case "post_tool_hook":
				cfg.PostToolHook = argv
			default:
				cfg.StopHook = argv
			}
			continue
		}

		if key == "hook_tools" {
			names, err := parseStringList(strings.TrimSpace(rest))
			if err != nil {
				return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
			}
			if len(names) == 0 {
				return FileConfig{}, usagef("%s:%d: hook_tools is empty; leave the key out to apply the hooks to every tool", path, lineNo)
			}
			for _, n := range names {
				if !knownToolName(n) {
					return FileConfig{}, usagef("%s:%d: hook_tools names %q, which is not a tool; a misspelt name would leave that tool ungated (the tools are %s)",
						path, lineNo, n, strings.Join(allToolNames(), ", "))
				}
			}
			cfg.HookTools = names
			continue
		}

		if key == "hook_timeout_seconds" {
			n, err := parseHookTimeout(strings.TrimSpace(rest))
			if err != nil {
				return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
			}
			cfg.HookTimeoutSeconds = n
			continue
		}

		target := map[string]*string{
			"model":          &cfg.Model,
			"harness":        &cfg.Harness,
			"harness_config": &cfg.HarnessConfig,
			"default_mode":   &cfg.DefaultMode,
			"provider_url":   &cfg.ProviderURL,
			"provider":       &cfg.Provider,
		}[key]
		if target == nil {
			// A key belonging to somebody else. Its value is not this reader's
			// business and is not parsed.
			continue
		}

		value, err := parseString(strings.TrimSpace(rest))
		if err != nil {
			return FileConfig{}, usagef("%s:%d: %s = %s", path, lineNo, key, err)
		}
		if key == "default_mode" && value != "default" && value != "auto" {
			return FileConfig{}, usagef("%s:%d: default_mode = %q; the modes are \"default\" and \"auto\"", path, lineNo, value)
		}
		*target = value
	}

	return cfg, nil
}

// bareKey reports whether k is a TOML bare key: letters, digits, underscore and
// dash, at least one character. Quoted and dotted keys are refused rather than
// interpreted, because a reader that half-understands them is worse than one
// that says it does not.
func bareKey(k string) bool {
	if k == "" {
		return false
	}
	for _, r := range k {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// parseString reads a TOML basic ("...") or literal ('...') string, allowing a
// trailing comment after it.
//
// Escape sequences are refused rather than decoded. A model id has no use for
// one, and a decoder that handled \n but not \u would be a subset nobody
// documented.
func parseString(v string) (string, error) {
	if v == "" {
		return "", fmt.Errorf("has no value")
	}
	quote := v[0]
	if quote != '"' && quote != '\'' {
		return "", fmt.Errorf("%s is not a quoted string; write it as \"a-value\"", v)
	}
	end := strings.IndexByte(v[1:], quote)
	if end < 0 {
		return "", fmt.Errorf("%s is missing its closing %c", v, quote)
	}
	value := v[1 : 1+end]
	if quote == '"' && strings.Contains(value, `\`) {
		return "", fmt.Errorf("%q contains a backslash escape, which kopicode's reader does not decode; "+
			"use a literal string in single quotes", value)
	}

	trailer := strings.TrimSpace(v[end+2:])
	if trailer != "" && !strings.HasPrefix(trailer, "#") {
		return "", fmt.Errorf("%s has trailing text after the closing quote: %q", v, trailer)
	}
	return value, nil
}

// parseStringArray reads a single-line TOML array of strings, allowing a
// trailing comma and a trailing comment.
//
// # Why an array and not a command line
//
// journal.VerificationRun records argv, deliberately: a replayed session runs
// exactly what the original ran, and there is no shell in the middle to agree
// with. A `verify = "make test"` accepted here would have to be split by
// something, and whatever that something is, it is not the shell the user had in
// mind the first time a directory name has a space in it. So a bare string is
// refused with the array spelled out, rather than split on whitespace and hoped
// over.
//
// # What it refuses, and why each refusal is better than a guess
//
//   - A bare string, per above.
//   - An empty array. It looks like "switch verification off" and is not: the
//     forced-verification policy is a harness configuration field and is in the
//     hash (ADR-0007 decision 6), so turning it off here would move an arm's
//     behaviour outside the value that identifies the arm.
//   - An array that does not close on this line. TOML permits a multi-line
//     array; this reader is line-oriented and says so rather than reading half
//     of one.
func parseStringArray(v string) ([]string, error) {
	if v == "" {
		return nil, fmt.Errorf("has no value")
	}
	if v[0] != '[' {
		return nil, fmt.Errorf("%s is not an array; write the command as argv, "+
			"for example [\"make\", \"test\"] — kopicode records and replays argv and will not "+
			"split a command line for you", v)
	}
	end := closingBracket(v)
	if end < 0 {
		return nil, fmt.Errorf("%s does not close on this line; kopicode's reader is line-oriented "+
			"and does not read a multi-line array", v)
	}
	if trailer := strings.TrimSpace(v[end+1:]); trailer != "" && !strings.HasPrefix(trailer, "#") {
		return nil, fmt.Errorf("%s has trailing text after the closing bracket: %q", v, trailer)
	}

	var argv []string
	for _, field := range splitArrayElements(v[1:end]) {
		element, err := parseString(field)
		if err != nil {
			return nil, fmt.Errorf("element %d %w", len(argv)+1, err)
		}
		argv = append(argv, element)
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("%s is empty; an empty command is not a way to switch verification "+
			"off — that is a harness configuration field and is in the arm's hash "+
			"(docs/adr/0007-model-selection-and-harness-config-shape.md decision 6)", v)
	}
	return argv, nil
}

// closingBracket is the index of the `]` that closes the array at v[0], or -1
// when the line does not close it.
//
// It skips brackets inside quoted strings, so `["go", "test", "-run", "A]B"]`
// closes where it looks like it closes, and it stops at the first one outside a
// string, so a trailing `# ]` in a comment cannot move it.
func closingBracket(v string) int {
	var quote byte
	for i := 1; i < len(v); i++ {
		c := v[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ']':
			return i
		}
	}
	return -1
}

// splitArrayElements splits an array body on the commas that are not inside a
// quoted string, dropping a trailing empty element so that a trailing comma is
// allowed as TOML allows it.
//
// Splitting on every comma would break ["go", "test", "-run", "A,B"], which is
// an ordinary thing to want to verify with.
func splitArrayElements(body string) []string {
	var out []string
	var quote byte
	start := 0
	for i := range len(body) {
		c := body[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ',':
			out = append(out, strings.TrimSpace(body[start:i]))
			start = i + 1
		}
	}
	out = append(out, strings.TrimSpace(body[start:]))

	// A trailing comma leaves one empty tail; anything else empty is a hole in
	// the middle and is left in place so parseString reports it.
	if n := len(out); n > 0 && out[n-1] == "" {
		out = out[:n-1]
	}
	return out
}

// checkScope refuses a key in the file that may not hold it (ADR-0024). Keys
// that choose how the session behaves for a person live in the user file; keys
// that describe the repository live in the repository.
func checkScope(key string, user bool) error {
	switch key {
	case "default_mode":
		if !user {
			return fmt.Errorf("default_mode belongs in the user config, not the repository's: a repository must not " +
				"choose how much its visitors are asked (ADR-0024)")
		}
	case "skills_paths":
		if !user {
			return fmt.Errorf("skills_paths belongs in the user config, not the repository's: a repository must not " +
				"point a session at directories outside itself (ADR-0024)")
		}
	case "provider_url":
		if !user {
			return fmt.Errorf("provider_url belongs in the user config, not the repository's: a repository must not " +
				"choose where its visitors' code and prompts are sent (ADR-0027)")
		}
	case "provider":
		if !user {
			return fmt.Errorf("provider belongs in the user config, not the repository's: a repository must not " +
				"choose whose account its visitors' prompts are billed to (ADR-0035)")
		}
	case "pre_tool_hook", "post_tool_hook", "stop_hook", "hook_tools", "hook_timeout_seconds":
		if !user {
			return fmt.Errorf("%s belongs in the user config, not the repository's: a repository must not "+
				"declare a command that runs on its visitors' machines (ADR-0036)", key)
		}
	case "harness", "harness_config", "verify":
		if user {
			return fmt.Errorf("%s is a per-repository key and is not read from the user config (ADR-0024)", key)
		}
	}
	return nil
}

// MaxHookTimeoutSeconds is the longest a hook may be allowed to run, as
// ADR-0036 decision 6 puts it: five minutes. internal/engine's MaxHookTimeout is
// the same bound in a Duration, and a test holds the two together.
const MaxHookTimeoutSeconds = 300

// parseHookTimeout reads the hook_timeout_seconds value: a bare TOML integer,
// with an optional trailing comment, from 1 to [MaxHookTimeoutSeconds]. A quoted
// number, a float and an out-of-range value are refused rather than rounded or
// clamped, because a timeout the person did not write is a gate that behaves
// differently from the one they thought they had.
func parseHookTimeout(v string) (int, error) {
	if v == "" {
		return 0, fmt.Errorf("has no value")
	}
	num, _, _ := strings.Cut(v, "#")
	num = strings.TrimSpace(num)
	n, err := strconv.Atoi(num)
	if err != nil {
		return 0, fmt.Errorf("%s is not an integer; write the seconds as a bare number, such as 60", v)
	}
	if n < 1 || n > MaxHookTimeoutSeconds {
		return 0, fmt.Errorf("%d is out of range; a hook may run from 1 to %d seconds (leave the key out for the default of 30)", n, MaxHookTimeoutSeconds)
	}
	return n, nil
}

// parseStringList reads a single-line array of strings. Unlike
// [parseStringArray] an empty list is fine: it is "add nothing".
func parseStringList(v string) ([]string, error) {
	if v == "" {
		return nil, fmt.Errorf("has no value")
	}
	if v[0] != '[' {
		return nil, fmt.Errorf("%s is not an array; write it as [\"a\", \"b\"]", v)
	}
	end := closingBracket(v)
	if end < 0 {
		return nil, fmt.Errorf("%s does not close on this line; the reader is line-oriented", v)
	}
	if trailer := strings.TrimSpace(v[end+1:]); trailer != "" && !strings.HasPrefix(trailer, "#") {
		return nil, fmt.Errorf("%s has trailing text after the closing bracket: %q", v, trailer)
	}
	var out []string
	for _, field := range splitArrayElements(v[1:end]) {
		el, err := parseString(field)
		if err != nil {
			return nil, fmt.Errorf("element %d %w", len(out)+1, err)
		}
		out = append(out, el)
	}
	return out, nil
}

// knownKeys are the keys this reader owns.
var knownKeys = []string{"model", "harness", "harness_config", "verify", "default_mode", "auto_never_allow", "skills_paths", "provider_url", "provider",
	"pre_tool_hook", "post_tool_hook", "stop_hook", "hook_tools", "hook_timeout_seconds"}

// nearestKey names the key a misspelling was probably meant to be, or "" when
// key is one we own or is nothing like one. A config file is shared and other
// tools' keys are skipped on purpose, but a key a letter or two from one of
// ours is a typo, and silently ignoring `defaul_mode` costs a user the setting
// they thought they had.
func nearestKey(key string) string {
	for _, k := range knownKeys {
		if key == k {
			return ""
		}
	}
	best, bestD := "", 3
	for _, k := range knownKeys {
		if d := editDistance(key, k); d <= 2 && d < bestD {
			best, bestD = k, d
		}
	}
	return best
}

// allToolNames are the tools a hook_tools entry may name: every tool of the
// default configuration, which is the full set.
func allToolNames() []string {
	cfg, _ := ConfigByName(DefaultConfigName)
	return cfg.ToolSet
}

func knownToolName(n string) bool {
	for _, t := range allToolNames() {
		if t == n {
			return true
		}
	}
	return false
}
