# Anthropic Messages-API stream fixtures

**Hand-authored from Anthropic's published streaming documentation, not recorded
from the live service** (no API key was available when they were written, KOP-253,
ADR-0049). They exercise the decoder against the documented event shapes; they do
not prove those shapes match what the service sends today. Replace them with
recorded ones when a key is available (`kopibench run --record-dir` does not cover
this provider yet).

- `text_turn.sse`: a text answer with cache usage.
- `tool_call.sse`: a thinking block, a text block, then a `tool_use` block whose
  arguments arrive as `input_json_delta` pieces.
- `error_midstream.sse`: an `error` event after the stream opened.
