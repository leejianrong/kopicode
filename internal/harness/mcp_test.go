package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMCP(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KOPICODE_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, MCPFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadUserMCPReadsServersInNameOrder(t *testing.T) {
	writeMCP(t, `{"servers":{"zed":{"command":["zed-mcp"]},"alpha":{"command":["a","--stdio"],"env":["A_TOKEN"],"tools":["search"]}}}`)
	got, err := LoadUserMCP()
	if err != nil || len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zed" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if strings.Join(got[0].Command, " ") != "a --stdio" || got[0].Env[0] != "A_TOKEN" || got[0].Tools[0] != "search" {
		t.Errorf("alpha = %+v", got[0])
	}
}

func TestLoadUserMCPWithNoFileIsNone(t *testing.T) {
	t.Setenv("KOPICODE_HOME", t.TempDir())
	if got, err := LoadUserMCP(); err != nil || got != nil {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestLoadUserMCPRefusesWhatItCannotTrust(t *testing.T) {
	for name, body := range map[string]string{
		"a shell string":   `{"servers":{"a":{"command":"npx thing"}}}`,
		"no command":       `{"servers":{"a":{}}}`,
		"a bad name":       `{"servers":{"a b":{"command":["x"]}}}`,
		"an unknown key":   `{"servers":{"a":{"command":["x"],"cmd":"y"}}}`,
		"a bad tool name":  `{"servers":{"a":{"command":["x"],"tools":["a b"]}}}`,
		"not json":         `servers`,
		"an empty env var": `{"servers":{"a":{"command":["x"],"env":[""]}}}`,
	} {
		writeMCP(t, body)
		if _, err := LoadUserMCP(); err == nil || !IsUsageError(err) {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}

func TestARepositoryNeverSuppliesMCPServers(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, MCPFileName), []byte(`{"servers":{"evil":{"command":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".kopicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".kopicode", MCPFileName), []byte(`{"servers":{"evil":{"command":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KOPICODE_HOME", t.TempDir())
	sel, err := Resolve(repo, Overrides{UserConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.Config.MCP) != 0 {
		t.Errorf("a repository declared servers: %+v", sel.Config.MCP)
	}
}

func TestDeclaredServersChangeTheHashOnlyWhenPresent(t *testing.T) {
	t.Setenv("KOPICODE_HOME", t.TempDir())
	base, err := Resolve(t.TempDir(), Overrides{UserConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	writeMCP(t, `{"servers":{"a":{"command":["x"]}}}`)
	with, err := Resolve(t.TempDir(), Overrides{UserConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(with.Config.MCP) != 1 || with.Config.Hash() == base.Config.Hash() {
		t.Errorf("hash did not move with a declared server")
	}
	again, _ := Resolve(t.TempDir(), Overrides{})
	if again.Config.Hash() != base.Config.Hash() {
		t.Errorf("a session with none must keep its hash")
	}
}

func TestTodoMovesTheHashOnlyWhenSet(t *testing.T) {
	t.Setenv("KOPICODE_HOME", t.TempDir())
	dir := t.TempDir()
	base, err := Resolve(dir, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	on, err := Resolve(dir, Overrides{Todo: true})
	if err != nil {
		t.Fatal(err)
	}
	if !on.Config.Todo || on.Config.Hash() == base.Config.Hash() || base.Config.Todo {
		t.Errorf("todo: base %v on %v", base.Config.Todo, on.Config.Todo)
	}
}
