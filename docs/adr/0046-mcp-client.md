# ADR-0046: An MCP client: servers declared by the user, tools gated one call at a time

*Accepted* 2026-12-30 by the owner (proposed 2026-12-25, KOP-262). The owner also ruled that KOP-263 adds no dependency: the stdio client is written in-tree, and a dependency is argued again at KOP-264 with a measured go.sum, binary-size and transitive-import diff. Builds on [ADR-0015](0015-mcp-server-front-end.md) (kopicode as an MCP *server*), [ADR-0016](0016-live-remote-consent-for-agent-orchestrated-sessions.md), [ADR-0017](0017-auto-consent-mode.md) and [ADR-0018](0018-tokenized-allowlist.md) (consent), [ADR-0024](0024-user-level-config.md) (what a repository may not declare) and [ADR-0036](0036-minimal-hooks.md) (the same shape of rule for a user-declared command). It adds a consent kind, which [ADR-0045](0045-competitive-with-the-reference-harnesses.md) decision 2 sends through an ADR. Whether to accept is the owner's call.

## Context

Claude Code, Codex CLI, opencode and oh-my-pi all speak MCP as a client, so a person can hand the agent a database, a browser or an issue tracker without that being built in (the 2026-12-23 survey, ADR-0045). kopicode is only the server half. The costs to weigh before any code:

- **A server is a program the person runs, and its tools are arbitrary.** The gate today knows a fixed set of built-in tools and one shell; every rule in ADR-0008 to ADR-0018 depends on kopicode being able to say what a call will do. An MCP tool is a name, a JSON schema and a description written by someone else, and the server may also lie about being read-only.
- **Tool descriptions go into the model's prompt.** That is text from the server's author in the context of a model that can run shell. The survey also lists many tool definitions as a cost for weak models.
- **The wire code is not shared.** The JSON-RPC handling for `serve` and `mcp` lives in `cmd/kopicode`, which the engine may not import. A client in `internal/` needs its own small framing for the one transport it supports; ADR-0045's "same JSON-RPC code" does not hold literally.

## Decision

1. **Declared in the user's own file, never a repository's.** A new file `mcp.json` beside `config.toml` (`KOPICODE_HOME`/`XDG_CONFIG_HOME` locate it, as ADR-0024). Not a key in `config.toml`: its parser reads flat keys only (ADR-0007 decision 2) and a table per server would break that. JSON needs no dependency. Shape: `{"servers": {"<name>": {"command": ["argv", ...], "env": ["NAME", ...], "tools": ["tool", ...]}}}`. A repository cannot declare, change or loosen a server, for the reason in ADR-0024 and ADR-0036 decision 2: a checked-in command run on every contributor's machine is a stranger's code.
2. **Stdio only.** The server is a subprocess spoken to over stdin and stdout. `command` is an argv array, never a shell string. Streamable HTTP and OAuth are a later decision (KOP-264) and bring a credential story of their own.
3. **The subprocess rule holds.** Each server names its directory (the session root) and builds its environment from the allowlist builder plus only the variables the entry names in `env`, whose values are read from kopicode's own environment and never written to the journal. It runs in its own process group through `internal/procgroup`, killed at session end. `internal/arch/subprocess_test.go` covers the call site without a waiver.
4. **Tools are pinned at session start.** `tools/list` is called once; a `tools/list_changed` notification is ignored for the rest of the session and noted in the journal. `tools`, if given, is an allowlist of that server's tool names to expose (the others are dropped, which also bounds the tool-definition cost). Without it every tool is exposed and a count over 20 across all servers is a startup warning. Descriptions are clipped to 1 KiB on a rune boundary *in the request only*; the journal keeps the full text.
5. **Naming.** A tool is exposed to the model as `mcp__<server>__<tool>`, the form other harnesses use (not verified against their source in the survey), so a name cannot collide with a built-in and a transcript says which server ran. A server or tool name outside `[A-Za-z0-9_-]` is refused at startup, not rewritten.
6. **Consent: every call asks, like `run_shell`.** A new `permission.Kind`, `mcp_tool`, with detail `<server>.<tool>` and the arguments as canonical JSON. It always requires consent: there is no tokenizer for an MCP call's effects, and a server's own `readOnlyHint` is untrusted input and is not consulted. A session grant is the exact kind and detail, as ADR-0009 settled; it is never widened to a server or a tool. Nothing here loosens consent into prefix or substring matching.
7. **Other modes.**
   - **`auto`** (ADR-0017): an MCP call is never auto-allowed. Auto mode allows what its tokenizer can prove harmless, and it cannot see inside a tool.
   - **Declared policy file** (ADR-0011, ADR-0018): a new optional `allow_mcp` list of exact `[server, tool]` pairs, any arguments. A pair absent from it is refused. It is a separate key, not an extension of `allow_commands`.
   - **Read-only sessions** (ADR-0019) and **protected paths** (ADR-0037): every MCP call is refused, because a write cannot be ruled out and a protected path cannot be seen.
   - **Hooks** (ADR-0036): `pre_tool` and `post_tool` apply by tool name through `hook_tools`. `post_tool` fires for MCP calls, which may have changed anything.
8. **Who reads it.** REPL and `run --print` read `mcp.json`. `serve`, `mcp` and `kopibench` do not, so one person's servers cannot change what a fleet or a benchmark does (ADR-0036 decision 3). A caller-supplied server list for `serve` is a separate decision, with a feature name and a wire row.
9. **The record.** Calls and results are ordinary `ToolCall` and `ToolResult` events; a result over 64 KiB spills to a blob and is never clipped (ADR-0033 caps only what the model sees). One additive event, `McpServerStarted`, records the name, argv, the server's reported name and version and the exposed tool names; `SessionStarted` records the server set only when one is configured, and the harness hash includes it only then, so every registered arm and recorded fixture keeps its hash. Replay and resume never start a server.
10. **A server that fails is a failure, not silence.** One that cannot start, or dies mid-session, makes its calls return an error result naming the server; it is never retried in the background without a journal event. The other tools keep working.

## What it does not protect against

A consented call runs with whatever the server has: its own network, files and credentials. The gate decides *whether a call starts*, not what it does, the same line ADR-0008 draws for shell. A malicious tool description can still steer the model; the clip limits size, not intent. The sandbox of [ADR-0048](0048-linux-shell-sandbox.md) covers `run_shell` only and does not contain an MCP server.

## Alternatives not taken

- **A repository-level `.mcp.json`.** Convenient, and the supply-chain shape ADR-0024 refused.
- **Trusting `readOnlyHint` to skip the prompt.** It is a claim by the thing being gated.
- **Per-server allow-all grants.** One yes would cover tools the person never saw.
- **The official Go SDK as a dependency.** Not taken for stdio (owner, 2026-12-30). It is reconsidered at KOP-264, where HTTP and OAuth are what an SDK would save; the story brings a measured diff first.
- **Exposing every server's tools without an allowlist option.** The tool-definition cost is the survey's warning, so the allowlist exists.

## Measurement

No gain is claimed and none is likely to be measurable on the corpus, which needs no external tools. Mock-provider tests with a recorded stdio server cover: the tool appears and is named right, every call asks, a grant is exact, `auto` refuses, a read-only session refuses, a policy file allows only the listed pair, a server that dies produces an error result, a repository `mcp.json` is never read, and a session with no servers hashes as before. `make bench-smoke` stays green with no hash change.

## Consequences

- KOP-263 builds it: a new `internal/mcpclient` package, the `mcp_tool` kind in `internal/permission`, the catalogue entries in `internal/engine`, the user-file loader in `internal/harness`, the new event in `internal/journal` and the README.
- `cmd/kopicode/capabilities.go` is untouched: nothing is added to the `serve` wire (ADR-0045 decision 2a).
- `serve` and `mcp` read no `mcp.json` (decision 8), so a `consent.request` never carries `mcp_tool` in this version and the `kind` enum in `docs/kopicode-serve-protocol.md` is unchanged. When a caller-supplied server list is decided, that ADR adds the kind to the enum and a feature name.

## Implementation notes (KOP-263)

Where the build differs from or settles something the text above leaves open:

- **Only the REPL starts servers.** `run --print` reads no user config at all, so it never reads `mcp.json` either; the decision that it could is not yet true. `allow_mcp` (exact `[server, tool]` pairs, in the policy file and `AllowlistPolicy.WithMCP`) is built and tested but has nothing to gate until a front end other than the REPL starts servers.
- **A session grant is exact**: it is keyed on server, tool and the arguments as compact JSON, so approving one call does not approve the same tool with other arguments.
- **A server that cannot start fails the open**, naming the server and the tail of its stderr, rather than starting the session without it.
- **The journal keeps whole descriptions as plain strings** in `McpServerStarted` (the spill walk does not reach a `Text` inside a slice); the request clips to 1 KiB. Declared `env` is journaled as `var_names`, names only.
- **The stdio client speaks the 2025-06-18 revision** and accepts whatever revision the server answers with. Server-initiated requests get `ping` answered and everything else refused; `tools/list_changed` is counted and ignored.
- **Not yet checked against a third-party server.** The tests use a fake one.
