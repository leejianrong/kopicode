package permission_test

import (
	"testing"

	"github.com/leejianrong/kopicode/internal/permission"
)

func mcpAction(server, tool, args string) permission.Action {
	return permission.Action{ID: "m1", Tool: "mcp__" + server + "__" + tool, Operation: permission.OperationMCP, MCPServer: server, MCPTool: tool, MCPArgs: args}
}

func TestAnMCPCallAlwaysAsksAndNamesServerToolAndArguments(t *testing.T) {
	d := newDirs(t)
	g := mustGate(t, d.root, fsResolver{}, mustAsk(t, permission.VerdictAllow))
	out, err := g.Check(t.Context(), mcpAction("tracker", "search", `{"q":"x"}`))
	if err != nil || !out.Allowed || !out.Required || out.Request.Kind != permission.KindMCPTool {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	if out.Request.Detail != `tracker.search {"q":"x"}` {
		t.Errorf("detail = %q", out.Request.Detail)
	}
	if _, err := mustGate(t, d.root, fsResolver{}, mustAsk(t, permission.VerdictDeny)).Check(t.Context(), mcpAction("tracker", "search", `{}`)); err == nil {
		t.Error("a declined MCP call was allowed")
	}
}

func TestAnMCPCallWithoutAServerOrToolIsRefused(t *testing.T) {
	d := newDirs(t)
	g := mustGate(t, d.root, fsResolver{}, mustAsk(t, permission.VerdictAllow))
	for _, a := range []permission.Action{mcpAction("", "search", "{}"), mcpAction("tracker", "", "{}")} {
		if out, err := g.Check(t.Context(), a); err == nil || out.Allowed {
			t.Errorf("%+v was allowed", a)
		}
	}
}

func TestAnMCPCallIsRefusedInAReadOnlySession(t *testing.T) {
	d := newDirs(t)
	g := mustGate(t, d.root, fsResolver{}, mustAsk(t, permission.VerdictAllow))
	g.SetReadOnly(true)
	if out, err := g.Check(t.Context(), mcpAction("tracker", "search", "{}")); err == nil || out.Allowed {
		t.Errorf("an MCP call ran in a read-only session: %+v, %v", out, err)
	}
}

func TestBenchAndAutoPoliciesDenyMCPCalls(t *testing.T) {
	d := newDirs(t)
	auto, err := permission.NewAuto(d.root, fsResolver{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]permission.Policy{"bench": mustBench(t, d.root), "auto": auto, "unattended": permission.NewUnattendedDeny()} {
		out, err := mustGate(t, d.root, fsResolver{}, p).Check(t.Context(), mcpAction("tracker", "search", "{}"))
		if err == nil || out.Allowed {
			t.Errorf("%s allowed an MCP call: %+v", name, out)
		}
	}
}

func TestAllowMCPMatchesExactPairsOnly(t *testing.T) {
	d := newDirs(t)
	pol, err := permission.NewAllowlist(d.root, fsResolver{}, [][]string{})
	if err != nil {
		t.Fatal(err)
	}
	if pol, err = pol.WithMCP([][]string{{"tracker", "search"}}); err != nil {
		t.Fatal(err)
	}
	g := mustGate(t, d.root, fsResolver{}, pol)
	if out, err := g.Check(t.Context(), mcpAction("tracker", "search", `{"q":1}`)); err != nil || !out.Allowed {
		t.Errorf("the listed pair was refused: %v", err)
	}
	for _, a := range []permission.Action{mcpAction("tracker", "search2", "{}"), mcpAction("tracker2", "search", "{}"), mcpAction("track", "search", "{}"), mcpAction("tracker", "sear", "{}")} {
		if out, err := g.Check(t.Context(), a); err == nil || out.Allowed {
			t.Errorf("%s.%s was allowed by a different pair's entry", a.MCPServer, a.MCPTool)
		}
	}
	if _, err := pol.WithMCP([][]string{{"only-one"}}); err == nil {
		t.Error("a one-name entry was accepted")
	}
}
