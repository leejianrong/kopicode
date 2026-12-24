package engine_test

import (
	"testing"

	"github.com/leejianrong/kopicode/internal/engine"
)

// KOP-251 at the engine seam: the harness setting reaches the request the
// provider sees, and is off unless the configuration turns it on.
func TestCacheControlReachesTheRequestOnlyWhenTheSettingIsOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		replies := []scriptedReply{{text: "Done."}}
		prov := script(t, replies, oneAttemptPerTurn(len(replies)))
		rec := &recordingProvider{inner: prov}
		h := newHarness(t, prov, map[string]string{"a.txt": "x\n"},
			withProvider(rec), withMaxTurns(2),
			func(c *engine.Config) { c.Selection.Config.CacheControl = on })
		if _, err := h.eng.Run(t.Context(), "say done"); err != nil {
			t.Fatalf("on=%v: Run: %v", on, err)
		}
		if len(rec.requests) == 0 {
			t.Fatalf("on=%v: the provider saw no request", on)
		}
		if got := rec.requests[0].CacheControl; got != on {
			t.Errorf("setting %v: request CacheControl = %v", on, got)
		}
	}
}
