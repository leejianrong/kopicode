# ADR-0049: A direct Anthropic provider, on an API key

*Accepted* 2026-12-30 under [ADR-0045](0045-competitive-with-the-reference-harnesses.md), which admits direct first-party providers; the specifics below follow [ADR-0035](0035-codex-subscription-provider.md) (the second provider family) and are for the owner to overrule. KOP-253.

## Context

Claude models reach kopicode only through OpenRouter. ADR-0045's survey lists direct providers as a gap against all four reference harnesses, and OpenRouter's `cache_control` pass-through (KOP-251) is a roundabout way to a feature the Anthropic API has natively.

## Decision

1. **A third provider family, `anthropic`.** `--provider anthropic` (or `provider = "anthropic"` in the user file) with `--model <id>`. `engine.Provider` stays one method; an `AnthropicClient` behind it speaks the Messages API (`POST /v1/messages`, streamed) and the stream gains a third constructor, `NewAnthropicStream`, keeping the raw bytes as ADR-0035 did.
2. **The credential is `ANTHROPIC_API_KEY`**, the name Anthropic's SDKs read, read from the environment only and in one place (the HTTP request builder), as `x-api-key`. `OPENROUTER_API_KEY` is never sent to Anthropic and this key is never sent anywhere else. It is never written to the journal, a blob, a log line or a fixture; `provider.APIKey` redacts itself on every rendering path.
3. **Unpinned, and never a benchmark arm.** The configuration name starts `anthropic:`, which is in the hash preimage, and `SessionStarted` records the host `api.anthropic.com`, so a direct run cannot be compared with a pinned one (ADR-0005, ADR-0027). The context window is unknown, as for a custom endpoint.
4. **REPL and `run --print` only.** `serve` and `mcp` refuse `--provider` and never read the user file's key, so no wire changes and no feature name is added (ADR-0045 decision 2a). A caller-supplied key for `serve` is a separate decision. Because `features` describes the `serve` wire, advertising this provider there would mislead; the card's "registered in capabilities" is therefore not done, deliberately.
5. **Mapping.** System messages become `system` blocks. Tool calls are `tool_use` blocks and tool results `tool_result` blocks in a user message, with same-role messages merged. `max_tokens` is required by the API and defaults to 8192 when the request names none. `Usage.Prompt` is input plus cache-read plus cache-write tokens, because `CacheRead` and `CacheWrite` are subsets of it in this code and Anthropic reports them beside `input_tokens`; cost is not reported and stays absent (ADR-0021). `stop_reason` maps to `tool_calls`, `length` or `stop`.
6. **`cache_control` is native.** The KOP-251 marker (`--cache-control`) is sent as a block-level `cache_control` on the same two messages. It is still off by default, and unmeasured (KOP-252).
7. **Reasoning effort is not sent.** The `--effort` scale (KOP-255) is not Anthropic's extended-thinking control; the run prints one note saying so. Thinking text, if a model sends it, is kept as reasoning.
8. **Errors and retries** behave as for the Codex client: a non-200 is the plain `APIError` with the whole body, not retried; a stream that goes silent or breaks after it opened is asked for again within the stream budget, each retry journaled.

## Not verified

No Anthropic key was available when this was written. The request body, the headers and the stream events are built from the published documentation, and the fixtures are **hand-authored from it, not recorded** (`internal/provider/testdata/anthropic/README.md`). A single live call with a real key is the check, and until it is done this provider is development-use only, as ADR-0035's was. That check is a spend (small) and needs the owner's key.

## Alternatives not taken

- **An OpenAI-compatible endpoint through `--provider-url`.** Anthropic's compatibility layer exists, but it drops features (caching control, usage detail) the direct API has, and the point is parity.
- **The official Go SDK.** A dependency for about 400 lines of well-bounded protocol; ADR-0045 decision 4 says to argue each one, and this one does not need it.
- **Subscription login.** Out of scope; ADR-0035's caution about borrowing a login applies.

## Consequences

- `internal/provider/anthropic.go`, one hook in `stream.go`, the family constants in `internal/harness`, `openAnthropicProvider` and the credential check in `internal/engine`, the error text in the two front ends, and the README.
- A direct run records `api.anthropic.com` as its provider host and is excluded from benchmark pooling by name.
