package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// MCPFileName is the user's MCP server declaration, beside config.toml (ADR-0046
// decision 1). Not a key in config.toml: that parser reads flat keys only
// (ADR-0007 decision 2), and a table per server would break it.
const MCPFileName = "mcp.json"

// MCPServer is one declared external MCP server (ADR-0046).
type MCPServer struct {
	Name    string
	Command []string
	// Env names variables, beyond the allowlist, that the server is given. Values
	// are read from the environment and never stored here.
	Env []string
	// Tools, when non-empty, is the allowlist of the server's tool names to expose.
	Tools []string
}

var mcpNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// LoadUserMCP reads mcp.json from [UserConfigDir]. A missing file is the ordinary
// case and yields none; a malformed one is a usage error naming the file. A
// repository never supplies servers: this reads the user's directory only, so a
// stranger's checkout cannot declare a command that runs on the user's machine.
//
// The shape is {"servers": {"<name>": {"command": [argv...], "env": [names...],
// "tools": [names...]}}}. Unknown keys are refused, not ignored: a typo in a
// declaration that gates a subprocess should not quietly loosen it.
func LoadUserMCP() ([]MCPServer, error) {
	dir := UserConfigDir()
	if dir == "" {
		return nil, nil
	}
	path := filepath.Join(dir, MCPFileName)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, usagef("%s: %v", path, err)
	}
	var file struct {
		Servers map[string]struct {
			Command []string `json:"command"`
			Env     []string `json:"env"`
			Tools   []string `json:"tools"`
		} `json:"servers"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, usagef("%s: %v (the shape is {\"servers\": {\"name\": {\"command\": [...], \"env\": [...], \"tools\": [...]}}})", path, err)
	}
	names := make([]string, 0, len(file.Servers))
	for n := range file.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []MCPServer
	for _, n := range names {
		s := file.Servers[n]
		switch {
		case !mcpNameRE.MatchString(n):
			return nil, usagef("%s: server name %q must be letters, digits, _ and - only; it is part of the tool name the model sees", path, n)
		case len(s.Command) == 0 || s.Command[0] == "":
			return nil, usagef("%s: server %q has no command; it is an argv array, never a shell string", path, n)
		}
		for _, e := range s.Env {
			if e == "" {
				return nil, usagef("%s: server %q lists an empty environment variable name", path, n)
			}
		}
		for _, t := range s.Tools {
			if !mcpNameRE.MatchString(t) {
				return nil, usagef("%s: server %q lists tool %q, which is not letters, digits, _ and -", path, n, t)
			}
		}
		out = append(out, MCPServer{Name: n, Command: s.Command, Env: s.Env, Tools: s.Tools})
	}
	return out, nil
}

// hashMCP writes the servers into the hash preimage, in name order.
func (c Config) hashMCP(p preimage) {
	for _, s := range c.MCP {
		p.strs("mcp_"+s.Name+"_command", s.Command)
		if len(s.Env) > 0 {
			p.strs("mcp_"+s.Name+"_env", s.Env)
		}
		if len(s.Tools) > 0 {
			p.strs("mcp_"+s.Name+"_tools", s.Tools)
		}
	}
}
