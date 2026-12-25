package harness_test

import (
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/harness"
)

// KOP-255. The effort changes what the provider does, so it is part of the arm,
// but only when set: every registered arm keeps its hash.
func TestEffortMovesTheHashOnlyWhenSet(t *testing.T) {
	cfg, ok := harness.ConfigByName(harness.DefaultConfigName)
	if !ok {
		t.Fatal("no default config")
	}
	if cfg.Effort != "" {
		t.Fatal("a registered arm sets an effort; every benchmark arm must keep its hash")
	}
	off := cfg.Hash()
	cfg.Effort = "high"
	high := cfg.Hash()
	if high == off {
		t.Error("setting an effort left the hash alone; the two would pool")
	}
	cfg.Effort = "low"
	if cfg.Hash() == high {
		t.Error("low and high hash the same")
	}
	cfg.Effort = ""
	if cfg.Hash() != off {
		t.Error("clearing it did not restore the original hash")
	}
}

func TestTheEffortFlagAndDeclaredKeyAcceptOnlyKnownLevels(t *testing.T) {
	sel, err := harness.Resolve(t.TempDir(), harness.Overrides{Effort: "medium"})
	if err != nil || sel.Config.Effort != "medium" {
		t.Fatalf("flag: err %v, Effort %q", err, sel.Config.Effort)
	}
	cfg, err := harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\neffort = \"high\"\n"))
	if err != nil || cfg.Effort != "high" {
		t.Fatalf("declared: err %v, Effort %q", err, cfg.Effort)
	}
	_, err = harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\neffort = \"extreme\"\n"))
	if err == nil || !strings.Contains(err.Error(), "low, medium or high") {
		t.Errorf("effort = extreme: err %v, want the levels named", err)
	}
	if err := harness.ValidateEffort("xhigh"); err == nil {
		t.Error("xhigh was accepted; only levels checked against a live route are")
	}
}

func TestACustomProviderURLGetsOneNoteAboutEffort(t *testing.T) {
	sel, err := harness.Resolve(t.TempDir(), harness.Overrides{Effort: "high", ProviderURL: "http://127.0.0.1:8080/v1", Model: "local"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(sel.Notes) != 1 || !strings.Contains(sel.Notes[0], "not sent to a custom provider URL") {
		t.Errorf("Notes = %q, want one note that the effort is not sent", sel.Notes)
	}
	plain, err := harness.Resolve(t.TempDir(), harness.Overrides{Effort: "high"})
	if err != nil || len(plain.Notes) != 0 {
		t.Errorf("OpenRouter: err %v, Notes %q, want none", err, plain.Notes)
	}
}
