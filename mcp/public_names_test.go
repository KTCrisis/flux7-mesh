package mcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KTCrisis/flux7-mesh/approval"
	"github.com/KTCrisis/flux7-mesh/registry"
)

func callTool(t *testing.T, s *Server, name string) rpcResponse {
	t.Helper()
	return sendRPC(t, s, rpcRequest{JSONRPC: "2.0", ID: float64(1), Method: "tools/call",
		Params: map[string]any{"name": name, "arguments": map[string]any{"path": "/x"}}})[0]
}

// The rule Antigravity and the Claude API apply to every tool name.
func TestToolsListNamesFitStrictClients(t *testing.T) {
	strict := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	s := hideServer(false)
	s.SupervisorAgents = []string{"claude"} // every virtual tool listed
	names := toolNames(t, s)
	if len(names) != 5+1+len(virtualTools) {
		t.Errorf("%d names listed, want every tool: %v", len(names), names)
	}
	for n := range names {
		if !strict.MatchString(n) {
			t.Errorf("%q would be dropped by a strict client", n)
		}
	}
}

// Both spellings reach the same tool, under the same policy, with the same
// name in the trace.
func TestCallAcceptsBothSpellings(t *testing.T) {
	for _, spelling := range []string{"fs_read_file", "fs.read_file"} {
		s := testServer()
		s.Handler.MCPForwarder = fakeForwarder{result: map[string]any{"content": []any{}}}
		if res := callTool(t, s, spelling); res.Error != nil {
			t.Fatalf("%s: %+v", spelling, res.Error)
		}
		got, _ := json.Marshal(s.Traces.Query("", "", 10))
		if !strings.Contains(string(got), `"tool":"fs.read_file"`) || strings.Contains(string(got), "fs_read_file") {
			t.Errorf("%s: trace does not carry the canonical name: %s", spelling, got)
		}
	}
}

// A rule written on the canonical name still refuses the public spelling.
func TestPublicSpellingDoesNotEscapeThePolicy(t *testing.T) {
	for _, spelling := range []string{"x_never", "x.never", "tf___dispatch"} {
		res := callTool(t, hideServer(false), spelling)
		if !strings.Contains(fmt.Sprint(res.Result), "Policy denied") {
			t.Errorf("%s was not refused: %+v", spelling, res)
		}
	}
}

func TestPublicSpellingOfOperatorToolsStaysRestricted(t *testing.T) {
	for _, spelling := range []string{"approval_resolve", "approval_pending", "grant_create", "grant_revoke"} {
		if res := callTool(t, testServer(), spelling); res.Error == nil ||
			!strings.Contains(res.Error.Message, "operator-only") {
			t.Errorf("%s callable by an ordinary agent: %+v", spelling, res)
		}
	}
	if res := callTool(t, testServer(), "mesh_catalog"); res.Error != nil {
		t.Errorf("mesh_catalog: %+v", res.Error)
	}
}

func TestSharedPublicNameIsRefused(t *testing.T) {
	s := testServer()
	s.Registry.LoadManual(&registry.Tool{Name: "fs_read.file", Source: "openapi"})
	res := callTool(t, s, "fs_read_file")
	if res.Error == nil || !strings.Contains(res.Error.Message, "ambiguous") {
		t.Errorf("a name shared by two tools was resolved: %+v", res)
	}
}

// The agent is told to call again under the name it knows.
func TestApprovalTextUsesTheClientSpelling(t *testing.T) {
	s := hideServer(false)
	s.Approvals = approval.NewStore(time.Minute)
	s.ApprovalChannel = "queue"
	text := fmt.Sprint(callTool(t, s, "x_ask").Result)
	if !strings.Contains(text, "call x_ask again") || !strings.Contains(text, "for x.ask,") {
		t.Errorf("approval text: %s", text)
	}
}
