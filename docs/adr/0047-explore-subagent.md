# ADR-0047: A read-only explore subagent, and not general delegation

*Accepted* 2026-12-30 by the owner as a design of record (proposed 2026-12-25, KOP-267). Nothing is scheduled: KOP-268 stays blocked on the KOP-261 measurement. Builds on [ADR-0019](0019-read-only-sessions.md) (read-only gate), [ADR-0033](0033-tool-output-cap.md) (what the model sees of a result), [ADR-0021](0021-usage-reporting.md) (usage) and the fork and handoff code that already gives a session a parent. Follows [ADR-0045](0045-competitive-with-the-reference-harnesses.md) decision 5: this is built only after plan mode and the todo list (ADR-0034) have a measurement. Whether to accept is the owner's call.

## Context

Claude Code, Codex, opencode and oh-my-pi all have subagents. The survey (`docs/research/2026-10-harness-survey.md`) says what they buy and what they cost: a subagent keeps a large search out of the main context and returns a distilled summary, but total tokens usually rise, the summary is lossy, a weak model delegates badly, and the quality win is "unverified". It lists subagents first among the traps for weak models. kopicode's users run exactly those models.

So the question is not whether to match the feature but what the smallest form is that keeps the one real benefit, context isolation for a search, and gives up the parts that fail for a weak model.

## Decision

1. **One tool, `explore`, one kind of child.** The argument is a single question in prose. The child is an ordinary engine session with the same model, provider route and harness config as its parent, and **only `read_file`, `list_dir` and `grep`.** No shell (a shell cannot be made read-only, ADR-0019), no writes, no `ask`, and no `explore`, so a child cannot start a child. Because it can only read, it never asks for consent and the gate is unchanged.
2. **Bounded in every direction.** Its own context, starting from the system prompt and the question only, not the parent's history. A turn cap (default 12) and a token budget (default a quarter of the parent's remaining budget), both declared in the child's `SessionStarted`. The result is a final message of at most 8 KiB, clipped on a rune boundary with a note saying so, and the prompt asks for `path:line` evidence for each claim so the parent can check it with its own `read_file`. A child that hits a cap returns what it has, labelled as incomplete.
3. **Not general delegation.** There is no tool that hands a child the ability to edit, run tests or carry out a plan, and this ADR does not open that door. The reasons are the survey's (a weak model's delegation errors and lossy summaries) and kopicode's own rules: two writers in one tree defeats the hash-anchored, fail-closed edit model; a child's shell would need its own consent path; and a parent cannot verify work it did not watch. Each is a decision to make on its own evidence.
4. **One journal rule holds.** The child has its own journal file, linked to the parent by the parent's session id and the `ToolCall` id of the `explore` call (the same kind of link a fork or handoff carries), so nothing is a parallel transcript and a replay of the parent shows the question, the bounded answer and the child's id, and can open the child's record. The parent's `ToolResult` holds the answer in full as returned; the clip in decision 2 is the only one and is announced in the text.
5. **Cost is reported, not hidden.** The child's usage is added to the parent's totals (ADR-0021) and shown separately in the result's metadata and in `/context`, so a person can see what exploring cost. A child's failure is an error result, never an empty success.
6. **Off by default, in the harness hash only when set.** `Config.Explore` (bool) adds the tool to the catalogue only when set, so a session without it has the same tool list, prompt and hash as today. The flag is `--explore` on the REPL and `run --print`. On `serve` and `mcp` it is a declared harness-config key for a caller to choose, and the child's events are not streamed in this version, so no wire row is needed beyond that key's feature name.
7. **Fleet safety.** An unattended session may use it only where its policy already allows reads, which is every policy; the child adds no write path. A caller that wants to forbid it leaves the key off.

## The measurement that decides

No gain is claimed. Same model and pinned route (ADR-0005, ADR-0007), two arms, `explore` absent and present, on tasks where finding the code is most of the work: a set built from the repositories larger than the corpus fixtures, since the 13-task corpus is small enough to read whole and cannot show an isolation benefit. Metrics: solve rate; total tokens and cost, which the survey expects to rise; the parent's context in use at the end; how often the answer's `path:line` claims are wrong (a spot check by reading); and how often the parent re-reads what the child already summarised. It is built only if the todo and plan-mode measurement (KOP-261) did not rule out extra structure for this model class, and it ships as "unmeasured" if the set is not built.

## Rejected

- **General subagents with tools and shell.** Decision 3.
- **A research tool that returns a model-written plan.** That is the approval-style plan mode ADR-0034 rejects, under another name.
- **Several explorers in parallel.** More cost for a model that already struggles to use one; revisit with data.
- **The child sharing the parent's context.** It defeats the isolation that is the only point.
- **Streaming the child's events over `serve`.** A wire addition for a feature that has no number yet.

## Consequences

- KOP-268 builds it: the catalogue entry and a child runner in `internal/engine`, the child-link field on `SessionStarted` in `internal/journal` (additive), the config key and flag in `internal/harness`, and the README.
- The read-only tool set is reused from ADR-0019's gate, not re-implemented.
- It adds one tool definition to the prompt, which the survey lists as a cost for weak models; that is another reason it is off by default.
