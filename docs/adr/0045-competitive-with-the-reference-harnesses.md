# ADR-0045: Be competitive with the reference harnesses, without giving up the fleet

*Accepted* 2026-12-30 by the owner (proposed 2026-12-23). The direction was set by the owner in conversation ("as competitive as possible, and keep cuttlefish-crew's reliability"); the specifics below, the tiebreak and the dependency stance, are for the owner to ratify. Amends [ADR-0029](0029-positioning-capable-harness.md) decisions 2 and 3. It does not touch any rule in AGENTS.md's boundaries section, and it leaves the consent ADRs (0008, 0011, 0016, 0017, 0018) as they are.

## Context

ADR-0029 said close the gap to Claude Code, Codex CLI, opencode and oh-my-pi, fleet first. The gap was never itemised or checked. A live survey on 2026-12-23 (primary docs and release pages; the agents read them through summarisers, so treat it as good evidence and not proof) found:

- **Missing here, present in most or all four:** plan mode, subagents, an MCP *client*, web fetch and search, LSP diagnostics, image input, harness-set prompt caching (`cache_control`), and direct first-party providers.
- **Present here:** hooks, skills, handoff, resume and fork, `serve` and `mcp` as first-class surfaces, a stricter consent gate than opencode's allow-all default, journal replay, and fail-closed anchored edits. oh-my-pi's "hashline" is the closest relative of the anchors, with a self-reported Feb 2026 study.
- **Not a gap everywhere:** only Codex sandboxes shell by default. Claude Code's is opt-in and described as not a security boundary, and opencode has none.
- **Unmeasured here:** no public benchmark number exists for kopicode. KOP-139 is the first.

## Decision

1. **Scope.** Everything in the first bullet above is admitted, as six epics: public evidence, cost and provider parity, loop parity, reach, safe by default, surfaces. Hooks, skills and handoff are not rebuilt; they are extended only where a story says so.
2. **Both goals, one tiebreak.** Fleet reliability and competitiveness are not ordered by epic. Two rules decide a collision: (a) a parity story must not change the `serve` wire, the journal's event schema or consent semantics except through the existing rules (a feature name for a wire addition, a versioned event, an ADR for consent); (b) a bug that breaks a fleet caller outranks any parity story.
3. **Evidence rule stays.** A claimed gain needs a measurement (ADR-0029 decision 5). A parity feature that is built to match another tool and has no measurement is described as unmeasured, not as an improvement.
4. **Dependencies.** Default stance is unchanged: shell out, no CGo, near-zero dependencies. The sandbox and LSP are subprocess work (bubblewrap or Landlock helpers, language servers). An MCP client is written in-tree on the same JSON-RPC code `serve` already has. A story that needs a dependency says which and why in its PR; this ADR does not pre-approve one.
5. **Order inside the epics.** Public evidence and cost and provider parity first: they close the most visible gaps and cost fleet callers least. Subagents come after plan mode and todo, because the survey's own evidence is that weak models do worse with them.
6. **Positioning copy.** The README's "tuned for cheap open-weight models" line is replaced when the first epic's numbers exist, not before.

## Alternatives not taken

- **Fleet only (ADR-0029 as written).** Leaves the visible gaps open and keeps kopicode out of a side-by-side comparison.
- **Parity at any cost.** Risks the wire and journal contracts cuttlefish-crew depends on.
- **Pre-approving dependencies.** Each one changes install and cross-compile promises; decide at the story.

## Consequences

- Six epics, KOP-E28 to KOP-E33, with stories; the board is the plan.
- ADR-0034 (plan mode, todo, reminders) and ADR-0031 (masking) get decided as part of the loop-parity epic.
- ADR-0029 decision 2's "(a) goes first" is replaced by the tiebreak above.
