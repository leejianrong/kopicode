package harness_test

import (
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/harness"
)

// ADR-0034, KOP-259: both settings change what the model is told, so they are
// part of the arm, but only when set: every registered arm keeps its hash.
func TestTurnNotesMoveTheHashOnlyWhenSet(t *testing.T) {
	cfg, _ := harness.ConfigByName(harness.DefaultConfigName)
	if cfg.TurnWarning != 0 || cfg.ReminderEvery != 0 {
		t.Fatal("a registered arm sets a turn note; every benchmark arm must keep its hash")
	}
	off := cfg.Hash()
	cfg.TurnWarning = 3
	w := cfg.Hash()
	cfg.ReminderEvery = 5
	both := cfg.Hash()
	if w == off || both == w {
		t.Error("a setting left the hash alone; the arms would pool")
	}
	cfg.TurnWarning, cfg.ReminderEvery = 0, 0
	if cfg.Hash() != off {
		t.Error("clearing both did not restore the original hash")
	}
}

func TestTurnNoteFlagsAndDeclaredKeys(t *testing.T) {
	three, five := 3, 5
	sel, err := harness.Resolve(t.TempDir(), harness.Overrides{TurnWarning: &three, ReminderEvery: &five})
	if err != nil || sel.Config.TurnWarning != 3 || sel.Config.ReminderEvery != 5 {
		t.Fatalf("flags: err %v, %d %d", err, sel.Config.TurnWarning, sel.Config.ReminderEvery)
	}
	cfg, err := harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\nturn_warning = 4\nreminder_every = 6\n"))
	if err != nil || cfg.TurnWarning != 4 || cfg.ReminderEvery != 6 {
		t.Fatalf("declared: err %v, %d %d", err, cfg.TurnWarning, cfg.ReminderEvery)
	}
	_, err = harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\nturn_warning = -1\n"))
	if err == nil || !strings.Contains(err.Error(), "0 (off) or more") {
		t.Errorf("turn_warning = -1: err %v", err)
	}
}
