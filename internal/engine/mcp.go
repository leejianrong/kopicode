package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/leejianrong/kopicode/internal/harness"
	"github.com/leejianrong/kopicode/internal/journal"
	"github.com/leejianrong/kopicode/internal/mcpclient"
	"github.com/leejianrong/kopicode/internal/parse"
	"github.com/leejianrong/kopicode/internal/permission"
	"github.com/leejianrong/kopicode/internal/tools"
)

// External MCP tools (ADR-0046, KOP-263). The servers are started at open, their
// tools pinned for the session, and each tool is exposed as mcp__<server>__<tool>
// behind the same permission gate as every other tool, with its own consent kind
// that always asks. The engine neither trusts a server's description of itself nor
// widens any rule because a tool claims to be read-only.

// mcpDescriptionBytes is how much of a tool's description the model is shown. The
// journal keeps the whole text.
const mcpDescriptionBytes = 1024

// mcpToolName is the name the model sees.
func mcpToolName(server, tool string) string { return "mcp__" + server + "__" + tool }

// mcpArgs holds a call's arguments as the model wrote them. Arguments are the
// server's to judge (the schema is opaque to the parser).
type mcpArgs struct{ raw json.RawMessage }

func (a *mcpArgs) UnmarshalJSON(b []byte) error { a.raw = append(a.raw[:0], b...); return nil }

// mcpSet is the session's started servers and what they expose.
type mcpSet struct {
	entries map[string]toolEntry
	schemas []parse.Schema
}

// add registers one more session tool.
func (s *mcpSet) add(e toolEntry) {
	s.entries[e.name] = e
	s.schemas = append(s.schemas, e.schema)
}

// startMCP starts each declared server in dir. A server that cannot start fails
// the open: the person declared it, and a session that quietly lacks it is not the
// session they asked for. Started servers are returned even on error so the caller
// can close them.
func startMCP(ctx context.Context, dir string, servers []harness.MCPServer) ([]*mcpclient.Client, error) {
	var clients []*mcpclient.Client
	seen := map[string]bool{}
	for _, s := range servers {
		if seen[s.Name] {
			return clients, fmt.Errorf("engine: MCP server %q is declared twice", s.Name)
		}
		seen[s.Name] = true
		c, err := mcpclient.Start(ctx, dir, mcpclient.ServerConfig{Name: s.Name, Command: s.Command, Env: s.Env, Tools: s.Tools}, nil)
		if err != nil {
			return clients, fmt.Errorf("engine: %w", err)
		}
		clients = append(clients, c)
	}
	return clients, nil
}

// newMCPSet builds the dispatch entries and wire schemas for started servers.
func newMCPSet(clients []*mcpclient.Client) (*mcpSet, error) {
	set := &mcpSet{entries: map[string]toolEntry{}}
	for _, c := range clients {
		for _, t := range c.Tools() {
			name := mcpToolName(c.Name(), t.Name)
			if _, dup := set.entries[name]; dup {
				return nil, fmt.Errorf("MCP tool %q is exposed twice", name)
			}
			if _, clash := toolByName[name]; clash {
				return nil, fmt.Errorf("MCP tool %q collides with a built-in tool", name)
			}
			schema := parse.Schema{
				Name:          name,
				Description:   "[MCP server " + c.Name() + "] " + clipBytes(t.Description, mcpDescriptionBytes),
				Opaque:        true,
				RawParameters: opaqueSchema(t.InputSchema),
			}
			set.schemas = append(set.schemas, schema)
			set.entries[name] = mcpEntry(name, c, t.Name, schema)
		}
	}
	return set, nil
}

// opaqueSchema is the server's input schema, or the empty object schema when it
// sent none, since a tool definition must carry a parameters object.
func opaqueSchema(raw json.RawMessage) json.RawMessage {
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

func mcpEntry(name string, c *mcpclient.Client, tool string, schema parse.Schema) toolEntry {
	return toolEntry{
		name:   name,
		op:     permission.OperationMCP,
		schema: schema,
		// A server's tool may change anything, so the turn earns a snapshot and a
		// post_tool hook, as a shell call does.
		mutates: true,
		newArgs: func() any { return new(mcpArgs) },
		action: func(args any, _ string, act *permission.Action) {
			act.MCPServer, act.MCPTool = c.Name(), tool
			act.MCPArgs = canonicalJSON(args.(*mcpArgs).raw)
		},
		run: func(ctx context.Context, _ *Engine, _ int, _ string, args any) (toolOutcome, error) {
			return callMCP(ctx, c, name, tool, args.(*mcpArgs).raw), nil
		},
	}
}

// callMCP runs one call and reports every failure as the tool's own outcome, so
// the model is told which server failed and the loop carries on. The error return
// of a tool's run is for faults of the harness, and a dead server is not one.
func callMCP(ctx context.Context, c *mcpclient.Client, name, tool string, args json.RawMessage) toolOutcome {
	res, err := c.Call(ctx, tool, args)
	if err != nil {
		return toolOutcome{output: err.Error(), err: &tools.Error{Tool: name, Fault: tools.FaultTask, Detail: err.Error()}}
	}
	out := toolOutcome{output: res.Text}
	if out.output == "" {
		out.output = "the tool returned no content"
	}
	if res.IsError {
		out.err = &tools.Error{Tool: name, Fault: tools.FaultTask, Detail: "the server reported the call failed"}
	}
	return out
}

// canonicalJSON is raw as compact JSON, or raw unchanged when it is not JSON.
func canonicalJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// withExtra is a catalogue plus the MCP schemas. The base names stay first.
type withExtra struct {
	base  parse.Tools
	extra map[string]parse.Schema
}

func (w withExtra) Schema(name string) (parse.Schema, bool) {
	if s, ok := w.extra[name]; ok {
		return s, true
	}
	return w.base.Schema(name)
}

func (w withExtra) Names() []string {
	names := append([]string(nil), w.base.Names()...)
	var more []string
	for n := range w.extra {
		more = append(more, n)
	}
	sort.Strings(more)
	return append(names, more...)
}

// recordMCP journals each started server and what it exposed (ADR-0046 decision 9).
func (e *Engine) recordMCP(ctx context.Context) error {
	for _, c := range e.cfg.MCP {
		name, version, proto := c.Info()
		ev := journal.McpServerStarted{Server: c.Name(), ServerName: name, ServerVersion: version, Protocol: proto, Dropped: c.Dropped()}
		for _, d := range e.cfg.Selection.Config.MCP {
			if d.Name == c.Name() {
				ev.Command = d.Command
			}
		}
		for _, t := range c.Tools() {
			ev.Tools = append(ev.Tools, journal.McpTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
		}
		if ev.Tools == nil {
			ev.Tools = []journal.McpTool{}
		}
		if _, err := e.append(ctx, 0, ev); err != nil {
			return err
		}
	}
	return nil
}

// journalMCPDecls maps the declared servers onto the journal's record of them.
func journalMCPDecls(servers []harness.MCPServer) []journal.MCPDecl {
	if len(servers) == 0 {
		return nil
	}
	out := make([]journal.MCPDecl, len(servers))
	for i, s := range servers {
		out[i] = journal.MCPDecl{Name: s.Name, Command: s.Command, VarNames: s.Env, Tools: s.Tools}
	}
	return out
}
