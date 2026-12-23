package registry

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// A tool has one identity and one spelling for MCP clients.
//
// The identity is the canonical name, `server.tool`: policies, traces, pins,
// grants and approvals use it, and the dot says where the server ends.
// MCP clients restrict tool names to letters, digits, "_" and "-" (the Claude
// API does; Antigravity drops the tool). They are given the public name, the
// same name with every other character replaced by "_".
//
// The replacement cannot be undone by reading the name (`a_b_c` may be
// `a.b_c` or `a_b.c`), so the way back always goes through the catalogue.

// maxPublicName is the longest tool name strict clients accept, their own
// prefix included; clientPrefix is the longest one seen for this mesh.
const (
	maxPublicName = 64
	clientPrefix  = "mcp__mesh7__"
)

// PublicName is the spelling of a canonical tool name given to MCP clients.
func PublicName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, name)
}

// PublicNames is the two-way table between canonical and public names, for one
// state of the catalogue.
type PublicNames struct {
	canonical map[string][]string // public name -> the canonical names that give it
	known     map[string]bool     // every canonical name
}

// PublicNames builds the table for the registered tools plus reserved, the
// names the caller serves itself.
func (r *Registry) PublicNames(reserved ...string) PublicNames {
	r.mu.RLock()
	defer r.mu.RUnlock()

	p := PublicNames{
		canonical: make(map[string][]string, len(r.tools)+len(reserved)),
		known:     make(map[string]bool, len(r.tools)+len(reserved)),
	}
	add := func(name string) {
		if p.known[name] {
			return
		}
		p.known[name] = true
		pub := PublicName(name)
		p.canonical[pub] = append(p.canonical[pub], name)
	}
	for name := range r.tools {
		add(name)
	}
	for _, name := range reserved {
		add(name)
	}
	return p
}

// Public returns the name to list for a canonical name. Tools that share a
// public name keep their canonical one: a strict client may refuse them, but
// no client can be led to call one for the other.
func (p PublicNames) Public(name string) string {
	pub := PublicName(name)
	if len(p.canonical[pub]) > 1 {
		return name
	}
	return pub
}

// Canonical returns the canonical name behind a name sent by a client, in
// either spelling. The canonical spelling wins. A name the catalogue does not
// know is returned as it is, for the caller to refuse or dispatch. A public
// name shared by several tools is an error: the mesh does not choose.
func (p PublicNames) Canonical(name string) (string, error) {
	if p.known[name] {
		return name, nil
	}
	switch c := p.canonical[name]; len(c) {
	case 0:
		return name, nil
	case 1:
		return c[0], nil
	default:
		c = append([]string(nil), c...)
		sort.Strings(c)
		return "", fmt.Errorf("ambiguous tool name %s: it can be %s", name, strings.Join(c, " or "))
	}
}

// WarnPublicNames logs, once per name, what strict clients may refuse: tools
// that share a public name, and names too long once the client adds its prefix.
func (r *Registry) WarnPublicNames(p PublicNames) {
	for pub, names := range p.canonical {
		if len(names) > 1 && r.firstWarning("shared:"+pub) {
			sort.Strings(names)
			slog.Warn("tools share a public name: listed under their canonical names, which strict MCP clients refuse",
				"public", pub, "tools", names)
		}
		if n := len(clientPrefix) + len(pub); n > maxPublicName && r.firstWarning("long:"+pub) {
			slog.Warn("tool name may be too long for strict MCP clients",
				"tool", names[0], "length_with_prefix", n, "limit", maxPublicName)
		}
	}
}

func (r *Registry) firstWarning(key string) bool {
	_, seen := r.warned.LoadOrStore(key, true)
	return !seen
}
