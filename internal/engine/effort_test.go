package engine_test

import (
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
	"github.com/leejianrong/kopicode/internal/journal"
)

// KOP-255 at the engine seam: the harness effort reaches the request and is
// recorded in SessionStarted, and an unset one leaves both empty.
func TestEffortReachesTheRequestAndTheSessionStartedEvent(t *testing.T) {
	for _, effort := range []string{"", "high"} {
		replies := []scriptedReply{{text: "Done."}}
		prov := script(t, replies, oneAttemptPerTurn(len(replies)))
		rec := &recordingProvider{inner: prov}
		h := newHarness(t, prov, map[string]string{"a.txt": "x\n"},
			withProvider(rec), withMaxTurns(2),
			func(c *engine.Config) { c.Selection.Config.Effort = effort })
		if _, err := h.eng.Run(t.Context(), "say done"); err != nil {
			t.Fatalf("effort %q: Run: %v", effort, err)
		}
		if len(rec.requests) == 0 {
			t.Fatalf("effort %q: the provider saw no request", effort)
		}
		if got := rec.requests[0].Effort; got != effort {
			t.Errorf("effort %q: request Effort = %q", effort, got)
		}
		started, ok := h.events()[0].Payload.(journal.SessionStarted)
		if !ok {
			t.Fatalf("first event is %T", h.events()[0].Payload)
		}
		if started.Effort != effort {
			t.Errorf("effort %q: SessionStarted.Effort = %q", effort, started.Effort)
		}
	}
}
