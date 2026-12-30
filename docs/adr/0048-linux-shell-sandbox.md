# ADR-0048: An opt-in Linux sandbox for `run_shell`, built on bubblewrap

*Accepted* 2026-12-30 by the owner (proposed 2026-12-25, KOP-271), with the backend left open: see the probe under [Acceptance note](#acceptance-note). Reopens [ADR-0008](0008-shell-isolation-accepted-risk.md) on the ground ADR-0045 gives (the survey found Codex sandboxes shell by default, Claude Code offers one, opencode has none). Builds on [ADR-0017](0017-auto-consent-mode.md) and [ADR-0036](0036-minimal-hooks.md) decision 7 (subprocess rules). Consent is not changed by this ADR. Whether to accept is the owner's call.

## Context

ADR-0008 accepted that a consented `run_shell` has the developer's full ambient privilege, and gave two reasons not to build a boundary: a Linux-only boundary marketed as "kopicode sandboxes shell" is true on one of three platforms, and the policy a coding agent needs (compilers, package managers, git) is hard to write. It named two triggers for revisiting, multi-user exposure and untrusted task input, and said the REPL stays uncontained. Two things have moved since: cuttlefish-crew runs unattended sessions through `serve`, which is the shape ADR-0008 said stops the accepted risk being right, and ADR-0045 admits closing the gap to Codex as a goal.

**Checked on the machine this was drafted on (2026-12-25):** `bwrap` 0.9.0 is installed and does not work. `bwrap --ro-bind / / --dev /dev true` fails with `setting up uid map: Permission denied`, and the same with `--unshare-net` fails on `loopback: Failed RTM_NEWADDR`. `/proc/sys/kernel/apparmor_restrict_unprivileged_userns` is `1`, the setting that restricts unprivileged user namespaces on recent Ubuntu. Having the binary is not having a sandbox, so decision 4's startup probe is required, and enabling it here needs a profile or a sysctl change that only the machine's owner can make (no sudo for agents). KOP-272's tests that need a working `bwrap` therefore skip, with a message, when the probe fails.

What was true in ADR-0008 still is: the gate decides whether a command starts and nothing decides what it may do once running; `auto` mode is not a sandbox (AGENTS.md).

## Decision

1. **A sandbox for `run_shell` only, Linux only, opt-in, built on bubblewrap (`bwrap`).** kopicode does not ship or link it. It looks for `bwrap` on `PATH`, shells out to it with a named directory and its own environment (ADR-0036 decision 7), and never installs it. No CGo, no dependency, and the static-binary promise holds: a person without `bwrap` loses only this feature.
2. **Landlock is the named alternative, not the first build.** It needs no external binary, but it only restricts access (it cannot hide a path or unshare the network before kernel 6.7's ABI 4), it needs a re-exec helper to apply, and its coverage varies by kernel. Bubblewrap gives a mount and network namespace where unprivileged user namespaces are allowed. Where they are restricted, as on the machine above, `bwrap` is unusable and a Landlock helper (which needs no namespace) is the follow-up decision, not a silent fallback.
3. **Modes.** `off` (today, the default), and `workspace-write`: the filesystem is read-only except the session root, a private `/tmp`, and extra paths the person lists (`sandbox_writable`, a user-file key, because a Go module cache or `~/.cache` must be writable for real builds); `.git` and `.kopicode` inside the root are read-only so a command cannot plant a git hook; the home directory is not mounted except what is listed; the network is off unless the session says `sandbox_network = 1`. A harder `read-only` mode is not offered: a shell that cannot write cannot run a build.
4. **Fail closed when asked for.** If a sandbox is requested and `bwrap` is missing, fails a startup probe, or the platform is not Linux, `run_shell` is refused with a message saying why and what to change. It does not run unsandboxed. A session with the sandbox off says nothing new, since that is today's declared posture.
5. **Default.** `off` in the REPL and `run --print`, where a person is present and ADR-0008's posture stands. For `serve` and `mcp` the caller chooses per session, and an unattended caller (`--policy-file` or `auto`) that does not choose is not given a silent default in this version. KOP-276 may propose making `workspace-write` the default for those after the sandbox has run for a while; that is a further ADR, not this one.
6. **Consent is unchanged.** `run_shell` still always asks (or is allowed by a declared policy or by `auto`'s tokenizer). The sandbox is a second layer under the gate, never a reason to skip a prompt, widen `auto`, or shorten its never-allow list. A command the tokenizer cannot account for is still denied.
7. **Said out loud.** The mode and the `bwrap` version are recorded in `SessionStarted` and a new additive field on the run result so a journal says whether a command ran contained. `kopicode version --json` reports a `shell_sandbox` feature (AGENTS.md: a wire addition ships with a feature name), and `session.start` gains an optional `sandbox` field with a row in `docs/kopicode-serve-protocol.md`. The mode is in the harness hash only when set.
8. **Honest scope in the README.** The text says "Linux only, `run_shell` only, needs bubblewrap", never "kopicode sandboxes shell" without the qualifier, on the ground ADR-0008 gave.

## What it does not protect against

- **macOS and Windows.** No sandbox exists there; the request is refused, not faked.
- **Everything outside `run_shell`.** File tools are governed by the gate and the root check, not by this. An MCP server (ADR-0046) and a hook command run unsandboxed.
- **Reads of what is mounted.** Anything in the root or an allowed path is readable, including a secret committed to the repository. The home directory is hidden by default, but the person can add it back.
- **A network opt-in.** With `sandbox_network = 1` a command can send the readable tree anywhere.
- **The model's own edits inside the root.** It can still write a malicious file there; the sandbox keeps a *command* from reaching outside.
- **Kernel and `bwrap` flaws, and a mount that is writable by design** (the root, `/tmp`, the listed paths).

## Alternatives not taken

- **Docker or another container runtime.** ADR-0008's reason stands: a second runtime on the host.
- **A sandbox on by default everywhere.** It breaks real builds until `sandbox_writable` is tuned, and ADR-0008's REPL reasoning is unchanged.
- **Silent fallback to unsandboxed.** The gate that is open when it is broken (ADR-0036).
- **Dangerous-command detection.** Rejected by ADR-0008 for the reason it gave.
- **Loosening consent because a sandbox exists.** Rejected here by decision 6, and by the AGENTS.md boundary.

## Measurement

No gain is claimed; this is a safety feature and is checked by tests, not by a benchmark number. The one measurable cost is that builds still pass: the corpus's 13 tasks and the Aider subset run with `workspace-write` and the tuned writable list must keep their solve rate, run on a machine where `bwrap` works, before any default is proposed. Tests: a write outside the root fails, a write under `.git` fails, the network is unreachable when off, a missing `bwrap` refuses rather than runs, the journal records the mode, and a session with the sandbox off hashes as before.

## Consequences

- KOP-272 builds the wrapper in `internal/tools` (the argv builder is one function, so what is consented to and what runs stay the same string, as `ShellArgv` already guarantees), KOP-273 the network switch, KOP-274 the read-only `.git`, KOP-275 the record and the wire field, KOP-276 the default question.
- ADR-0008 gains a one-line pointer to this ADR; its trust model text is unchanged because the default is still `off`.

## Acceptance note

Accepted 2026-12-30. Decisions 3 to 8 (modes, fail closed, consent unchanged, the record, honest scope) hold for either backend. Decisions 1 and 2, bubblewrap first, are **not** settled: the owner asked for a Landlock probe before KOP-272 chooses.

**Probe on the machine above (2026-12-30, kernel 7.0.0-44-generic):** `landlock` is in `/sys/kernel/security/lsm`, and `landlock_create_ruleset(NULL, 0, LANDLOCK_CREATE_RULESET_VERSION)` returns ABI **8**, so filesystem rules and the TCP connect and bind rules (ABI 4 and later) are available without a user namespace. `bwrap` on the same machine still fails. So here Landlock works unprivileged and bubblewrap does not.

What that changes and what it does not:
- **KOP-272 starts with a spike on both backends** and picks the one that works unprivileged on a default install, recording what each could and could not do. Landlock is the likelier first backend on this evidence.
- **Landlock cannot subtract from a granted tree**, so a read-only `.git` inside a writable root means granting write to each of the root's other children, not to the root. It restricts TCP only, not UDP or Unix sockets, so "network off" must be worded for what it covers. It needs a self re-exec helper that applies the rules before `exec`, because the Go runtime is multi-threaded.
- **A one-machine probe is one data point.** It does not say what other kernels or distributions allow; the startup probe in decision 4 stays required for either backend.
