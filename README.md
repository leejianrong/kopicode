# kopicode

A terminal coding agent whose harness is tuned for cheap open-weight models. It repairs malformed tool calls, edits through
hash anchors that reject when the file has moved instead of guessing, syntax-checks every edit, and will not report success until
your project's own tests pass. One engine runs the same way from your terminal, a script, or another agent.

https://github.com/user-attachments/assets/c85718fa-2d2d-4c0d-8151-833ca1d6fe24

```mermaid
flowchart LR
    you["you, in a terminal"] --> repl["kopicode<br/>(REPL)"]
    script["a script"] --> run["kopicode run --print<br/>(one task, JSON out)"]
    agent["an agent<br/>(Claude Code, cuttlefish, …)"] --> mcp["kopicode mcp<br/>kopicode serve"]
    ci["the benchmark"] --> bench["kopibench"]
    repl & run & mcp & bench --> engine["one engine<br/>tool-call repair · anchored edits<br/>syntax gate · forced verification<br/>permission gate"]
    engine --> model["any OpenRouter model<br/>(pinned provider), a Codex<br/>subscription, or your own endpoint"]
    engine --> repo["your repo<br/>+ git shadow refs<br/>+ the session journal"]
```

**Status:** pre-1.0. [v0.5.0](https://github.com/leejianrong/kopicode/releases/latest) is the latest release (binaries for Linux,
macOS and Windows) and `main` is ahead of it, with recorded runs on real repositories in
[`docs/dogfood-runs/`](docs/dogfood-runs/). Five models are registered. Two of them, `qwen/qwen3-coder-next` and
`minimax/minimax-m2`, are measured on the 13-task corpus, and both pass 12 of 13 and fail the same task, so the corpus does
not yet separate them. The other three (`z-ai/glm-5.2`, `deepseek/deepseek-v3.2`, `deepseek/deepseek-v4.1-flash`) have been
driven on real tasks but not scored on the corpus. No public benchmark has been run yet. There is no sandbox: an approved shell
command runs with your privileges ([why](docs/adr/0008-shell-isolation-accepted-risk.md)). Questions and bugs go in
the [issue tracker](https://github.com/leejianrong/kopicode/issues).

## Quick start

You need an [OpenRouter](https://openrouter.ai/keys) API key. The pre-built binary needs
nothing else; building from source needs Go 1.26.10 or later.

```bash
# install the latest release into ~/.local/bin (checks it against SHA256SUMS)
curl -fsSL https://raw.githubusercontent.com/leejianrong/kopicode/main/scripts/install.sh | sh

# or build from source
git clone https://github.com/leejianrong/kopicode.git && cd kopicode && make build   # -> bin/kopicode; put it on your PATH

export OPENROUTER_API_KEY="..."   # read from the environment only; a .env file is not loaded
cd your-project
kopicode                          # starts the REPL in the current directory
```

Type a task at the prompt. The model reads files, proposes edits and, when it needs to, runs
a shell command. Two things always stop and ask first: running a shell command, and writing
outside the project. Edits inside the project are the agent's job and are not gated.

```
[perm] run_shell needs your consent
       command: go test ./...
allow? [y]es / [N]o / [a]lways for this exact request, or type what to do instead:
```

`y` allows this call; `a` allows that exact request for the session (an exact match, never a
directory or a command prefix); Enter or `n` denies. Anything else you type also denies, and
the text goes to the model as a suggestion: `use uv and a venv` (or `no, use uv`) refuses the call and
tells the agent what you want instead. A sentence that starts with "yes" is still a suggestion, never a yes.
`Ctrl-C` cancels the turn in flight without ending the session.

Your first task is best a small, well-described bug in a repo with tests:
[`docs/trying-kopicode.md`](docs/trying-kopicode.md) walks through two real ones. A one-line fix cost about $0.04.

## Usage

**Interactively**, as above. Pick a model with `--model` (default `qwen/qwen3-coder-next`; an unknown id is refused at
startup with the list printed). Pin a repository's choice so everyone gets the same one:

```toml
# .kopicode/config.toml
model = "minimax/minimax-m2"
```

Precedence is `--model` / `--harness`, then this file, then your user config ([Reference](#reference)), then the
built-in default. No environment variable is in that chain.

**As a one-shot**, with the record as newline-delimited JSON on stdout:

```bash
kopicode run --print "fix the failing test in ./parser"
```

It refuses shell commands and out-of-project writes unless a policy file says otherwise
([wire and exit codes](docs/run-print-protocol.md), and
[how to let a run use the shell](docs/run-print-protocol.md#letting-a-run-use-the-shell)).

**From another agent**, as an MCP server. Five tools (`kopicode_start`, `kopicode_submit`, `kopicode_cancel`,
`kopicode_close`, `kopicode_handoff`), session events as progress notifications, and a required `consent_mode` that says who
answers permission requests:

```bash
claude mcp add kopicode -- kopicode mcp
```

kopicode reads `OPENROUTER_API_KEY` from the environment it is launched with. If your client
does not pass yours through, give it the key with the client's own option (for Claude Code,
`-e OPENROUTER_API_KEY=...`, which stores the key in that client's config).

`kopicode serve` is the same sessions over NDJSON JSON-RPC for an orchestrator that spawns
kopicode as a child (or, with `--listen <socket>`, a long-lived process whose sessions survive its client
restarting); `kopicode version --json` lists the protocol version and the features
your binary supports, so a client can require one. See [`docs/kopicode-mcp.md`](docs/kopicode-mcp.md) and
[`docs/kopicode-serve-protocol.md`](docs/kopicode-serve-protocol.md).

### In the REPL

- `/context` shows how much of the model's window the session is using, what it has spent and the provider-reported cost.
- `/mode auto` (or `kopicode --mode auto`) stops the prompts for shell inside the project, keeping a fixed never-allow list;
  `/mode default` brings them back.
- `--protect <path>` (repeatable, also on `run --print`; `protected_paths` over `serve` and `mcp`) makes a path the task said
  not to touch refuse writes and tells the model to stop and say so instead of working around it
  ([ADR-0037](docs/adr/0037-protected-paths.md); a guard, not a sandbox).
- `/handoff [goal]` drafts a handoff document (one model call, session unchanged), opens it in `$VISUAL`/`$EDITOR` if set, and
  on a `y` ends the session and starts a fresh one from it, with verification reset to not run
  ([ADR-0026](docs/adr/0026-handoff.md)).
- `/skills` lists reusable task instructions and `/<name> [task]` runs one (see the Configuration table).
- `/exit` (or `/quit`) ends the session.

## How unattended sessions are kept safe

Nobody is at a terminal to say yes, so a caller picks one of three answerers for shell
commands and writes outside the project:

| `consent_mode` | Who answers | Use it for |
| --- | --- | --- |
| `auto` | the harness: shell inside the project runs; a fixed never-allow list (`sudo`, `rm` outside the project, forced `git push`, a download piped into a shell, writes outside, a global `pip`/`npm` install, `git reset --hard`, `--no-verify`) is refused | your own repo, on your own machine |
| `remote_interactive` | the calling agent, per action, live | open-ended work with a supervisor |
| `unattended_policy` | a declared allowlist (`--policy-file`) | a fixed, known set of commands |

Command lines are tokenized, every command in them is checked, and anything that cannot be
analysed is refused. None of this is a sandbox; real containment is the caller's job
([ADR-0017](docs/adr/0017-auto-consent-mode.md), [ADR-0018](docs/adr/0018-tokenized-allowlist.md)).

## How it works, and what it has measured

A model's harness (prompt structure, tool surface, parse-and-repair, verification loop) moves
its measured coding ability by a large margin, and open-weight models have the most headroom
because they get the least harness attention. The gains kopicode bets on are generic
reliability work, in order of expected payoff:

1. **Tool-call parse-and-repair.** Weak models emit malformed JSON and invented tool names;
   accepting several formats and feeding back a specific error beats burning the turn.
2. **An edit tool where the model never reproduces file content.** `read_file` returns
   per-line anchors and `edit_file` rejects when they no longer match
   ([ADR-0006](docs/adr/0006-hash-anchored-edits-and-failure-attribution.md)).
3. **Forced verification.** The loop runs your tests after edits and will not report success
   without them.

Measured, not asserted: on the frozen 13-task corpus both pinned arms
(`qwen/qwen3-coder-next` and `minimax/minimax-m2`) pass 12 of 13 and fail the *same* task, for
about $0.17 and $0.29 a run. The corpus does not yet separate the two models; the result and
what it says about the corpus are in
[`docs/paired-ab-qwen-vs-minimax-m2-v2.md`](docs/paired-ab-qwen-vs-minimax-m2-v2.md). Every
number comes from a pinned provider and quantization, because an unpinned A/B is not
evidence ([`docs/provider-pin.md`](docs/provider-pin.md)). You can rerun it free against a
mock provider with `make bench-smoke`.

The opt-in switches in [Harness switches](#harness-switches) are each measured on small scenarios (one to three tiny Python
repositories, mostly `qwen/qwen3-coder-next`), which show what a switch does and not how often; all three are off by default:

- `--leftover-note`: on a rename task, 1 of 20 runs left the old name with the note against 2 of 20 without. A lead, not a gain
  ([run](docs/dogfood-runs/2026-10-25-kop-226-leftover-note/README.md)).
- `--edit-aftercare`: the note reached the model in all 3 sessions where an edit left dead code, and none of the 3 fixed it
  ([run](docs/dogfood-runs/2026-11-07-kop-232-aftercare/README.md)).
- `--verify-changed-only`: after a plain `ls` in a repository whose tests already fail, 10 of 10 sessions went off task and
  edited an unrelated file without it, 0 of 10 with it on qwen (3 of 10 on `deepseek/deepseek-v3.2`) ([run](docs/dogfood-runs/2026-11-07-kop-233-verify-changed-only/README.md)).
  But a wrong file generated into a git-ignored directory went unnoticed in 10 of 10 with it, so it is not the default
  ([run](docs/dogfood-runs/2026-11-07-kop-235-verify-changed-only-limits/README.md)).

## Prompt caching

Every request carries the whole history, so provider prompt caching is the largest saving there is:
DeepSeek and Qwen read cached input at about a tenth of the price, GLM at about a fifth, Moonshot at a
quarter. A cache hits only on an exact prefix, so kopicode keeps history strictly append-only (the system
prompt and the tool list never change within a session, and a test fails if any request alters an earlier
message), and sends one stable `x-session-id` per session so OpenRouter keeps routing follow-ups to the
provider that holds the cache. `/context` shows how many prompt tokens were cache hits and says so when
none were. Which routes cache is the provider's business: DeepSeek, GLM and Moonshot do it automatically.
Qwen documents an explicit `cache_control` marker, and kopicode does not send it: in one live run on the pinned
`parasail/bf16` route the marker was accepted and changed nothing, because that provider already caches implicitly
(cached tokens 0, then 4,352, with and without it), though not reliably request to request (one miss in six),
so watch the hit rate in `/context` rather than assuming it.

## External tools over MCP

The interactive REPL can use tools from MCP servers you run
([ADR-0046](docs/adr/0046-mcp-client.md)). Declare them in `mcp.json` beside `config.toml`
(`~/.config/kopicode/`, or `$KOPICODE_HOME`):

```json
{"servers": {"tracker": {"command": ["tracker-mcp", "--stdio"], "env": ["TRACKER_TOKEN"], "tools": ["search"]}}}
```

`command` is an argv array, never a shell string. `env` names the variables, beyond a short built-in
list, the server may see (the provider key and `GIT_*` are never passed). `tools` narrows what is
offered. A repository can never declare a server: only your own file is read. Each tool reaches the
model as `mcp__<server>__<tool>`, the list is fixed at session start, and the whole description is
journaled (the request clips it to 1 KiB). **Every call asks**, showing the server, tool and arguments;
`auto` mode and read-only sessions refuse them, and the model's claim that a tool is read-only changes
nothing. Only stdio servers are supported, and `serve`, `mcp`, `run --print` and `kopibench` do not
start any. Not verified against a third-party server yet: the tests use a fake one.

## Todo list

`--todo` (or `todo = 1` in a declared harness config) gives the model a flat `todo` tool
([ADR-0034](docs/adr/0034-reminders-todo-and-turn-warnings.md)). Each call sends the whole list
(`items` of `text` and `status`: `pending`, `in_progress` or `done`, at most one `in_progress`) and replaces the
last one. The list exists only as those journaled calls, so it survives `--resume`; the REPL prints it as a
checklist each time it changes. Off by default, and unmeasured: the tool definition costs a weak model context,
and no gain is claimed.

## Plan mode

`kopicode --plan` (REPL), `kopicode run --print --plan`, `session.start` with `plan_mode: true` on `serve` and
`kopicode mcp` start a session that can read, search, ask and keep a `todo` list, and nothing else: the gate refuses
file writes, shell and MCP calls before any consent policy is asked, so it holds under `auto` too (which
`read_only` cannot, because shell can write). The refusal says plan mode is on. In the REPL, `/plan on` and
`/plan off` switch it, and only that command, typed by you, ends it; over `serve` and `mcp` it ends with a new session.
Nothing waits for an approval of the plan
([ADR-0034](docs/adr/0034-reminders-todo-and-turn-warnings.md) amendment 1). A plan-mode toggle is not journaled, but
every refusal is, as a tool result. Feature name `session.plan_mode`.

## Reference

**Your own defaults** live in `~/.config/kopicode/config.toml` (`$XDG_CONFIG_HOME/kopicode` or
`$KOPICODE_HOME` if set). Only the interactive `kopicode` reads it; `run --print`, `serve`, `mcp`
and `kopibench` never do, so your preferences cannot change what a script or a benchmark runs.

```toml
model = "minimax/minimax-m2"
default_mode = "auto"                      # start in auto mode (see /mode)
auto_never_allow = ["terraform apply"]     # added to the built-in list, never replacing it
skills_paths = ["~/work/shared-skills"]    # more places to look for skills
```

`auto_never_allow` also works in a repository's file and the two lists add up. `default_mode` and
`skills_paths` are refused there: a repository must not decide how much its visitors are asked.
An `AGENTS.md` beside the user config is given to the model before the repository's own, and is
recorded in the journal. [ADR-0024](docs/adr/0024-user-level-config.md).
Every `AGENTS.md` from the repository root down to the directory you start in is loaded too, the nearest
last, up to 32 KiB in all: a file over the cap is dropped whole, furthest first, never cut, and the
session start lists each file and says which were dropped. [ADR-0032](docs/adr/0032-agents-md-hierarchy.md).

**Hooks** (ADR-0036) are commands of yours that kopicode runs at three points, set in the same user
config. Each is an argv array, never a shell string, and runs in the project root:

```toml
pre_tool_hook  = ["scripts/guard"]         # before a tool call: can only refuse it
post_tool_hook = ["gofmt", "-l", "."]      # after a call that changed the tree: its output is shown to the model
stop_hook      = ["make", "lint"]          # when the model tries to finish: a failure sends it back to work
hook_tools     = ["write_file", "run_shell"]   # optional: the tools the first two apply to (default: all)
hook_timeout_seconds = 60                      # optional: how long a hook may run, 1 to 300 (default 30)
```

The command gets the event as JSON on stdin (the hook point, the tool, its arguments, the session id
and the turn). Exit `0` passes. Anything else is a failure: a non-zero exit, a timeout (30 seconds, or `hook_timeout_seconds`)
or a command that cannot start. A failed gate is never read as a pass. For `pre_tool`, exit `2` is the
deliberate no, and what it printed to stderr is the reason the model and you both see:

- `pre_tool` refusing a call stops it before you are asked about it. A pass is not an allow: the
  usual consent prompt still comes after, so a hook can tighten what runs and never loosen it.
- `post_tool` cannot undo the call. What it prints, or how it failed, is added after the result.
- `stop` runs after the project's own verification. A refusal goes back to the model as feedback; the
  third refusal in a row ends the session as `stop_gate_failed` (exit code 1), never as a success.

A repository's `.kopicode/config.toml` cannot declare a hook (it is refused, as `default_mode` is):
a checked-in command would run on every contributor's machine. The hook environment carries your
`PATH`, home and locale and no more: never the provider key, and not `GIT_DIR` or other overrides. Set
anything else in the command itself, for example `["env", "FOO=1", "make", "lint"]`. Every run is
a `HookRan` event in the journal with its full output, and a resumed session never runs a hook again.
Only the interactive `kopicode` runs hooks.

**Against a local model or a proxy** (ADR-0027): `--provider-url` (or `provider_url` in the user config,
never a repository's) sends requests to any OpenAI-compatible endpoint instead of OpenRouter, which is
the cheap way to try the harness or test an integration.

```bash
kopicode --provider-url http://localhost:11434/v1 --model qwen2.5-coder:7b     # Ollama, no key needed
KOPICODE_PROVIDER_API_KEY=... kopicode --provider-url https://llm.example.com/v1 --model my-model
```

Your OpenRouter key is never sent to that host. The key for it is `KOPICODE_PROVIDER_API_KEY`, optional
for a loopback address and required otherwise. `http` is accepted for loopback only. These runs are
unpinned, are named `custom:` in the harness hash and so never pool with a measured arm, report no context
window, and cannot anchor a benchmark number. `serve` and `mcp` take the same flag.

**On a ChatGPT/Codex subscription** (ADR-0035): `--provider codex` (or `provider = "codex"` in the user config,
never a repository's) uses the login Codex CLI already made, read from `~/.codex/auth.json` (or `CODEX_HOME`).
Sign in with Codex CLI first; kopicode only reads the file, refuses one that other users can read, and does not
refresh it, so an expired token tells you to run Codex CLI once. Name a model the backend serves.

```bash
kopicode --provider codex --model gpt-5.6-luna
```

This is for your own interactive and `run --print` use. `serve` and `mcp` refuse `--provider`, so a resident
process never spends one person's subscription on other people's sessions. These runs are unpinned, are
named `codex:` in the harness hash, report no cost (a subscription has no per-token price) and cannot anchor a
benchmark number. The login's token is sent only to the Codex backend and is never written to the journal.

**On a direct Anthropic API key** (ADR-0049): `--provider anthropic --model <id>` with `ANTHROPIC_API_KEY` in the environment
speaks Anthropic's Messages API directly, with no OpenRouter in between. The key is sent only to `api.anthropic.com` and never written
to the journal, a blob or a log; `OPENROUTER_API_KEY` is never sent there. The run is unpinned, named `anthropic:` in the harness hash,
reports no cost and cannot anchor a benchmark number, and `--effort` is not sent to it. `--cache-control` uses Anthropic's own
marker here. `serve` and `mcp` refuse `--provider`. **Not yet checked against the live service**: the request and stream shapes come
from Anthropic's documentation and the test fixtures are hand-authored from it, so treat it as development use until one real call
has been made with a key.

### Harness switches

If the model goes in circles (the same call with the same result three times, or three failed edits to one
file, with nothing written in between) the REPL tells it so and what to try instead
([ADR-0028](docs/adr/0028-stall-detector.md)). `--stall-threshold N` changes the count and `0` turns it off.

A `run_shell` or `grep` result over 32 KiB is shown to the model as its start and its end with a note saying how much
was left out; the journal keeps all of it ([ADR-0033](docs/adr/0033-tool-output-cap.md)). `--output-cap N` changes the
limit and `0` shows everything.

`--leftover-note` (off by default; `leftover_note = 1` in a declared harness config) adds one more thing after a passing
verification: if an identifier that two or more of the model's own edits removed from a line, and none added, still appears in
the tree, the model is told once where. It exists for a rename that stops one place short while the tests still pass. It never
blocks a stop, and each time it fires the journal holds a `LeftoverNoted` event ([ADR-0039](docs/adr/0039-leftover-name-note.md)).

`--cache-control` (off by default; `cache_control = 1` in a declared harness config) puts an ephemeral cache marker on the system
message and on the last user or assistant message, for a route that caches only on an explicit marker, such as Anthropic or Gemini
through OpenRouter. It is not on for any registered model: the pinned `qwen/qwen3-coder-next` route caches implicitly and ignores it,
and no marker has been checked live on a route that needs one, so what it saves is unmeasured (KOP-252).

`--turn-warning N` and `--reminder-every N` (both off by default; `turn_warning` and `reminder_every` in a declared harness config) add a short
note to the last tool result of a turn, on the wire only: the journal keeps the result unmodified. The warning says how many turns are
left for the prompt when N remain and again at one. The reminder repeats the task (clipped to 500 bytes) every N turns and once after a
forced verification rejected the tree, and never on a turn that already carries a warning or a stall note ([ADR-0034](docs/adr/0034-reminders-todo-and-turn-warnings.md)).
Nothing here has a measurement yet (KOP-261), so no setting is on for any registered model or by default.

`--effort low|medium|high` (`effort = "high"` in a declared harness config) asks the provider for that reasoning effort, sent as
`reasoning.effort` to OpenRouter and to the `codex` provider. It is unset by default, so the model uses its own, and a model that has no
effort control may ignore it. A custom `--provider-url` is sent nothing and prints one note saying so. The OpenRouter field follows its
documented shape, and the Codex one is not verified against the live subscription endpoint; neither has a measured effect on solve rate or
cost here. The effort is in `SessionStarted` and in the harness hash, so a run with one is never pooled with a run without.

`--edit-aftercare` (off by default; `edit_aftercare = 1` in a declared harness config) tells the model, on the result of a Python edit,
when the edit left a `return` or `raise` followed at the same indentation by a line that can never run, which is what a rewrite of
a function looks like when the edit's range ended at its `def` line. The check itself always runs and is recorded on the `EditApplied`
event (`unreachable`) and in `kopicode sessions -report`; the flag only decides whether the model is told
([ADR-0040](docs/adr/0040-edit-left-code-behind-note.md)).

`--verify-changed-only` (off by default; `verify_changed_only = 1` in a declared harness config) limits forced verification to a turn
whose tool calls changed the working tree. Without it, a turn that ran any shell command is verified, even `ls`, and a failing suite the
session never touched is shown to the model as "this change is not finished". With it, the tree before the session's first changing call is
read once, each later turn is compared with the last snapshot, and a turn that left the tree as it was gets no verification and no message
(its `TurnSnapshot` carries `unchanged`). A change that only touches files git ignores, such as a build into `bin/`, is not seen
as a change ([ADR-0042](docs/adr/0042-verify-only-a-changed-tree.md)).

A session is bounded: each prompt gets at most **100 model calls** in the REPL and **20** in `run --print` and the benchmark (the turn cap), and the
session at most 2M tokens. A task that needs more ends with `stop: max_turns` rather than
running on; the work done so far stays in the tree, and replying continues it with a fresh
allowance. To raise the cap for a repository, declare `max_turns` in a harness config
([`docs/harness-tuning.md`](docs/harness-tuning.md)).

### Sessions and the journal

`kopicode sessions` lists past sessions; `--resume <id>` and `--fork <id>:<turn>` continue or
branch one. `--session-id <id>` (REPL and `run --print`) names a new session, so a program that launches
kopicode knows which journal is its own; it is refused, with nothing written, if the id is not a safe
directory name (letters, digits, `.`, `_`, `-`) or already has a record. `kopicode sessions -report <id>` digests one session's journal (how it ended, turns, tokens, cost,
verification, edits and rejections, tool-call routes, syntax gate, consent, the final message, and any final message that names a file as changed which the journal shows no edit to), each line with
the `seq` it came from; `-json` for a script. Every session is a journal under `.kopicode/sessions/`; everything printed is
derived from it. A program that reads a journal from disk starts at [`docs/journal-on-disk.md`](docs/journal-on-disk.md).

### Configuration

| Setting | Where | Notes |
| --- | --- | --- |
| `OPENROUTER_API_KEY` | environment | required; never written to the journal or logs |
| `KOPICODE_PROVIDER_API_KEY`, `provider_url` | environment, and the user config or `--provider-url` | only with a custom endpoint (ADR-0027); the first is never sent to OpenRouter and the second never read from a repository |
| `KOPICODE_STREAM_IDLE_SECONDS` | environment | optional, whole seconds, default 180; `0` removes the limit. A model stream that opens and then sends no data (keep-alive comments do not count) for that long is ended and the reply is asked for again, up to three sends in all, each retry a `ProviderRetried` event with `cause` `stream silent`, `stream broken` or `stream incomplete` and the error whole in `detail`. A stream that keeps sending is never cut off, however long. A reply that broke after text was shown leaves that text on screen, and the retry's text follows it. Every front end reads it, `serve` and `mcp` included; OpenRouter, custom endpoints and the Codex provider alike (KOP-220, KOP-221, KOP-224) |
| `provider`, Codex CLI's `auth.json` | the user config or `--provider`; the login file | only with the Codex provider (ADR-0035); never read from a repository, never by `serve` or `mcp` |
| `model`, `harness`, `harness_config` | `.kopicode/config.toml` or flags | flags win; `model` can also come from the user config |
| `default_mode`, `auto_never_allow`, user `AGENTS.md` | `~/.config/kopicode/` | interactive `kopicode` only |
| `pre_tool_hook`, `post_tool_hook`, `stop_hook`, `hook_tools`, `hook_timeout_seconds` | `~/.config/kopicode/config.toml` only | interactive `kopicode` only; refused in a repository's file ([ADR-0036](docs/adr/0036-minimal-hooks.md)) |
| turn cap and other bounds | a declared harness config (`--harness-config`) | for example `max_turns = 40` when a session stops with `max_turns`; local-only, never anchors a published number. See [`docs/harness-tuning.md`](docs/harness-tuning.md) |
| per-language examples | [`docs/examples/`](docs/examples/) | Go, JavaScript/TypeScript, Python, multi-language |
| skills: reusable task instructions | `<name>/SKILL.md` under `.agents/skills`, `.kopicode/skills`, `~/.config/kopicode/skills`, or `skills_paths` in the user config; `~/.claude/skills` and `~/.agents/skills` are read as fallbacks | the convention Claude Code, Codex and Cursor read. `/skills` lists them, `/<name> [task]` runs one, Tab completes the name. A repository's skill beats a personal one of the same name. The model is also shown the ones inside the project once per session, in `run --print`, `serve` and `mcp` as well (feature `skills.catalogue`; only the repository's own, never your personal ones). `/skills` and `/<name>` are interactive `kopicode` only ([ADR-0014](docs/adr/0014-skills-mechanism.md), [ADR-0025](docs/adr/0025-skills-discovery-and-commands.md)) |

## Documentation

- [`docs/trying-kopicode.md`](docs/trying-kopicode.md) — first tasks, with real repositories
- [`docs/adr/`](docs/adr/README.md) — every decision and why, one page each
- [`docs/background.md`](docs/background.md) — prior art, what is deliberately not being
  built, and the history behind the design
- [`docs/PRD.md`](docs/PRD.md) — requirements and scope
- [`docs/RELEASING.md`](docs/RELEASING.md) — how a release is cut

## Contributing

Read [`CONTRIBUTING.md`](CONTRIBUTING.md) for setup and workflow. Agents working in this
repository follow [`AGENTS.md`](AGENTS.md).

## Licence

Apache-2.0. See [`LICENSE`](LICENSE).
