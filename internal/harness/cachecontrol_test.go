package harness_test

import (
	"strings"
	"testing"

	"github.com/leejianrong/kopicode/internal/harness"
)

// KOP-251. The cache marker changes the request bytes, so it is part
// of the arm, but only when set: every registered arm keeps its hash.
func TestCacheControlMovesTheHashOnlyWhenSet(t *testing.T) {
	cfg, ok := harness.ConfigByName(harness.DefaultConfigName)
	if !ok {
		t.Fatal("no default config")
	}
	if cfg.CacheControl {
		t.Fatal("a registered arm has CacheControl on; every benchmark arm must keep its hash")
	}
	off := cfg.Hash()
	cfg.CacheControl = true
	if cfg.Hash() == off {
		t.Error("turning the marker on left the hash alone; the two would pool")
	}
	cfg.CacheControl = false
	if cfg.Hash() != off {
		t.Error("turning it back off did not restore the original hash")
	}
}

func TestDeclaredCacheControlIsZeroOrOne(t *testing.T) {
	on, err := harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\ncache_control = 1\n"))
	if err != nil || !on.CacheControl {
		t.Fatalf("cache_control = 1: err %v, CacheControl %v", err, on.CacheControl)
	}
	off, err := harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\ncache_control = 0\n"))
	if err != nil || off.CacheControl {
		t.Fatalf("cache_control = 0: err %v, CacheControl %v", err, off.CacheControl)
	}
	if _, err := harness.LoadDeclaredConfig(writeDeclared(t, "base = \""+harness.DefaultConfigName+"\"\ncache_control = 2\n")); err == nil ||
		!strings.Contains(err.Error(), "0 (off) or 1 (on)") {
		t.Errorf("cache_control = 2: err %v, want the 0-or-1 message", err)
	}
}

func TestTheCacheControlFlagTurnsItOn(t *testing.T) {
	sel, err := harness.Resolve(t.TempDir(), harness.Overrides{CacheControl: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !sel.Config.CacheControl {
		t.Error("the flag did not set CacheControl")
	}
}
