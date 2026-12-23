package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/KTCrisis/flux7-mesh/approval"
	"github.com/KTCrisis/flux7-mesh/grant"
	"github.com/KTCrisis/flux7-mesh/internal/match"
	"github.com/KTCrisis/flux7-mesh/policy"
	"github.com/KTCrisis/flux7-mesh/proxy"
	"github.com/KTCrisis/flux7-mesh/registry"
	"github.com/KTCrisis/flux7-mesh/trace"
)

// JSON-RPC 2.0 types

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	// omitempty matters on the client side: JSON-RPC defines a notification as
	// an object with NO id member, so emitting "id": null turns it into a
	// request with a null identifier. Lenient servers let it pass; strict ones
	// (the official TypeScript SDK, hence huggingface.co/mcp) answer -32600.
	// Safe because outgoing ids start at 1 — a 0 id would be dropped here.
	ID     any            `json:"id,omitempty"`
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// MCPTool is the MCP tool format.
type MCPTool struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	InputSchema MCPSchema `json:"inputSchema"`
	// Annotations are the upstream's own hints about the tool's behaviour.
	// Nil when the server sent none. They are claims, not facts: the spec
	// itself says not to trust them from an untrusted server.
	Annotations *MCPAnnotations `json:"annotations,omitempty"`
}

// MCPAnnotations mirrors the MCP tool annotations. Each hint is a pointer so
// "not sent" stays distinct from "sent as false": readOnlyHint=false is a
// statement, its absence is not.
type MCPAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// MCPSchema describes the input parameters of an MCP tool.
type MCPSchema struct {
	Type       string             `json:"type"`
	Properties map[string]MCPProp `json:"properties,omitempty"`
	Required   []string           `json:"required,omitempty"`
}

// MCPProp describes a single property in an MCP tool schema.
//
// When MCPProp is unmarshalled from an upstream MCP server response, the full
// raw JSON is preserved in Raw so it can be passed through verbatim on
// re-export. This keeps schema constructs like "anyOf", "items", "enum" and
// nested object schemas intact — mesh7 stays a pure proxy and never has
// to understand JSON Schema itself. Virtual/local tools can still be built
// with a plain {Type, Description} literal; in that case Raw is empty and
// MarshalJSON falls back to the shallow form.
type MCPProp struct {
	Type        string          `json:"type,omitempty"`
	Description string          `json:"description,omitempty"`
	Raw         json.RawMessage `json:"-"`
}

// UnmarshalJSON preserves the raw JSON of a property while also decoding the
// shallow Type and Description fields for the registry's internal use.
func (p *MCPProp) UnmarshalJSON(data []byte) error {
	p.Raw = make(json.RawMessage, len(data))
	copy(p.Raw, data)

	var shallow struct {
		Type        string `json:"type"`
		Description string `json:"description"`
	}
	// A shallow decode failure is not fatal — we still have Raw for passthrough.
	_ = json.Unmarshal(data, &shallow)
	p.Type = shallow.Type
	p.Description = shallow.Description
	return nil
}

// MarshalJSON emits the preserved raw schema when available (upstream tools)
// and otherwise falls back to the shallow {type, description} form used by
// locally-defined virtual tools.
func (p MCPProp) MarshalJSON() ([]byte, error) {
	if len(p.Raw) > 0 {
		return p.Raw, nil
	}
	shallow := struct {
		Type        string `json:"type,omitempty"`
		Description string `json:"description,omitempty"`
	}{Type: p.Type, Description: p.Description}
	return json.Marshal(shallow)
}

// Server runs the MCP stdio protocol.
type Server struct {
	Registry         *registry.Registry
	Policy           *policy.Engine
	Traces           *trace.Store
	Approvals        *approval.Store
	Handler          *proxy.Handler
	MCPManager       *Manager
	AgentID          string        // agent ID for policy evaluation in MCP mode
	HideDenied       bool          // drop from tools/list what the policy can only deny
	UserID           string        // human the agent acts for, when the credential carried one
	SessionID        string        // optional session ID (set externally or auto-generated at initialize)
	ClientSession    string        // the client's own label for the conversation (X-Session-Id), declared, not proven
	SupervisorMode   bool          // when true, hide approval.* virtual tools from agents
	SupervisorAgents []string      // agent ID globs allowed to see approval tools in supervisor mode
	ApprovalChannel  string        // queue | tty | tty-fallback (empty = tty-fallback, see config.ApprovalConfig)
	ApprovalWait     time.Duration // non-blocking calls wait this long for an automatic decision (0 = none)

	// ttyPrompt overrides promptTTY in tests (a real /dev/tty prompt would block).
	ttyPrompt func(toolName string, params map[string]any) (*bool, string)
}

// approvalChannelAction maps an approval.channel value to routing behavior:
// tryTTY — attempt the interactive /dev/tty prompt before the queue;
// failClosed — if the TTY is unavailable, deny instead of falling back to the queue.
func approvalChannelAction(channel string) (tryTTY, failClosed bool) {
	switch channel {
	case "queue":
		return false, false
	case "tty":
		return true, true
	default: // "tty-fallback" or unset — historical behavior
		return true, false
	}
}

// isSupervisorAgent reports whether the current agent is a declared supervisor
// (SupervisorAgents glob). Supervisor agents are the only MCP callers allowed to
// mutate the governance plane — create/revoke grants and resolve approvals —
// because those actions bypass human_approval. With no supervisor configured,
// no MCP agent can; operators use the loopback/admin-gated HTTP API instead.
func (s *Server) isSupervisorAgent() bool {
	return match.GlobAny(s.SupervisorAgents, s.AgentID)
}

// Run starts the MCP server on stdin/stdout.
func (s *Server) Run() error {
	return s.Serve(os.Stdin, os.Stdout)
}

// HandleRequest dispatches a single JSON-RPC request and returns the response.
// For notifications (no ID, e.g. "notifications/initialized"), the returned
// response has a zero JSONRPC field — callers should check this and skip
// writing a response (stdio) or return 202 (HTTP).
func (s *Server) HandleRequest(req rpcRequest) rpcResponse {
	return s.HandleRequestWith(req, trace.Context{})
}

// HandleRequestWith handles one request within the caller's trace context: the
// HTTP transport builds it from Traceparent (or X-Trace-Id), so a gateway in
// front of the mesh and the mesh's own span land in the same trace. An empty
// context gives the call a trace of its own, as on stdio.
func (s *Server) HandleRequestWith(req rpcRequest, tc trace.Context) rpcResponse {
	slog.Debug("MCP request", "method", req.Method, "id", req.ID)

	// A notification is never answered, known or not: there is no id to answer
	// to, and a strict client closes the connection on an error with a null one.
	if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
		return rpcResponse{}
	}

	var resp rpcResponse
	resp.JSONRPC = "2.0"
	resp.ID = req.ID

	// On stdio there are no headers: the trace context, if any, travels in
	// params._meta (SEP-414).
	if tc.TraceID == "" {
		if tp := metaTraceparent(req.Params); tp != "" {
			tc = trace.NewContext(tp, "")
		}
	}

	// A modern request (version in params._meta, see era_server.go) must name
	// a version this server speaks, or learn which ones it does.
	version := requestVersion(req.Params)
	modern := version != ""
	if modern && version != modernProtocolVersion {
		resp.Error = &rpcError{
			Code:    errUnsupportedProtocolVersion,
			Message: "Unsupported protocol version: " + version,
			Data:    map[string]any{"supported": exportVersions, "requested": version},
		}
		return resp
	}

	switch req.Method {
	case "server/discover":
		resp.Result = s.handleDiscover()
	case "initialize":
		if s.SessionID == "" {
			s.SessionID = trace.NewID()
		}
		slog.Info("MCP session started", "session_id", s.SessionID)
		resp.Result = s.handleInitialize()
	case "tools/list":
		list := s.handleToolsList()
		if modern {
			// Filtered per agent, changed by reloads and pins: not cacheable.
			list["resultType"], list["ttlMs"], list["cacheScope"] = "complete", 0, "private"
		}
		resp.Result = list
	case "tools/call":
		resp.Result, resp.Error = s.handleToolsCall(req.Params, tc)
		if modern && resp.Error == nil {
			resp.Result = complete(resp.Result)
		}
	case "ping":
		// The 2026-07-28 revision removed ping; it stays for legacy clients.
		if modern {
			resp.Error = &rpcError{Code: -32601, Message: "Method not found: ping"}
			break
		}
		resp.Result = map[string]any{}
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)}
	}
	return resp
}

// Serve runs the MCP server on the given reader/writer.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	slog.Info("MCP server starting", "agent", s.AgentID, "tools", len(s.Registry.All()))

	reader := bufio.NewReader(r)

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				slog.Info("MCP server: stdin closed")
				return nil
			}
			return fmt.Errorf("read stdin: %w", err)
		}

		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			s.writeError(w, nil, -32700, "Parse error")
			continue
		}

		resp := s.HandleRequest(req)

		// Notifications produce a zero-value response — skip writing.
		if resp.JSONRPC == "" {
			continue
		}

		s.writeResponse(w, resp)
	}
}

func (s *Server) handleInitialize() map[string]any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities": map[string]any{
			// the list changes when an upstream is added, changed or removed
			// while the mesh runs; the stdio proxy sends the notification
			"tools": map[string]any{"listChanged": true},
		},
		"serverInfo": map[string]any{
			"name":    "flux7-mesh",
			"version": "0.1.0",
		},
	}
}

// deniedOnly is alwaysDenied when hide_denied is on: tools/list then leaves
// out what this agent can never call.
func (s *Server) deniedOnly(t *registry.Tool) bool {
	return s.HideDenied && s.alwaysDenied(t)
}

// alwaysDenied reports whether every path through the policy ends in deny for
// this agent and tool: the fallthrough action and every conditional rule
// before it, each tightened by the dispatcher floor. Grants lift
// human_approval only, never deny, so such a tool can never be called and
// hiding it from the catalogue loses nothing.
func (s *Server) alwaysDenied(t *registry.Tool) bool {
	if s.Policy == nil {
		return false
	}
	floor := s.floor(t)
	final := func(action string) string {
		return policy.Tighten(policy.Decision{Action: action}, floor).Action
	}
	sd := s.Policy.Explain(s.AgentID, t.Name)
	if final(sd.Action) != "deny" {
		return false
	}
	for _, c := range sd.Conditional {
		if final(c.Action) != "deny" {
			return false
		}
	}
	return true
}

// approvalRequiredText tells the agent what to relay to its user. The agent
// cannot approve its own call (approval.resolve is operator-only), so the
// message names the human's ways to decide and what the agent does next:
// calling again under calledAs, the name the client knows.
func approvalRequiredText(id, tool, calledAs string, seconds int) string {
	return fmt.Sprintf("Approval required (id: %s) for %s, valid %ds.\n"+
		"Ask the user to approve it, with one of:\n"+
		"  mesh approve %s        (terminal)\n"+
		"  the Approvals page of flux7-console\n"+
		"  POST /approvals/%s/approve on the mesh HTTP port\n"+
		"Once approved, call %s again with the same arguments: the approved call runs once.",
		id, tool, seconds, id, id, calledAs)
}

// floor is the proxy's floor for a tool (dispatcher and pin), or the
// dispatcher floor alone when the server runs without a proxy handler.
func (s *Server) floor(t *registry.Tool) string {
	if s.Handler != nil {
		return s.Handler.Floor(t)
	}
	return t.DispatchFloor()
}

// applyFloors is the proxy's ApplyFloors, or the dispatcher floor alone
// when the server runs without a proxy handler.
func (s *Server) applyFloors(d policy.Decision, t *registry.Tool) policy.Decision {
	if s.Handler != nil {
		return s.Handler.ApplyFloors(d, t)
	}
	return policy.Tighten(d, t.DispatchFloor())
}

// virtualTools are the names this server answers itself, outside the registry.
var virtualTools = []string{
	"approval.resolve", "approval.pending",
	"grant.create", "grant.list", "grant.revoke",
	"mesh.catalog",
}

func (s *Server) handleToolsList() map[string]any {
	tools := s.Registry.All()
	mcpTools := make([]MCPTool, 0, len(tools))

	for _, t := range tools {
		if s.deniedOnly(t) {
			continue
		}
		// Build input schema from tool params
		props := make(map[string]MCPProp)
		var required []string

		for _, p := range t.Params {
			if len(p.RawSchema) > 0 {
				// Upstream MCP tool: pass the raw schema through verbatim so
				// constructs like anyOf, items, enum and nested objects stay
				// intact for downstream agents. mesh7 does not interpret
				// or rebuild JSON Schema — it just proxies it.
				props[p.Name] = MCPProp{Raw: p.RawSchema}
			} else {
				// Virtual/local tool, OpenAPI or CLI import: build a shallow
				// {type, description} property from the registry fields.
				propType := p.Type
				if propType == "" {
					propType = "string"
				}
				props[p.Name] = MCPProp{
					Type:        propType,
					Description: fmt.Sprintf("%s parameter (%s)", p.Name, p.In),
				}
			}
			if p.Required {
				required = append(required, p.Name)
			}
		}

		mcpTools = append(mcpTools, MCPTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: MCPSchema{
				Type:       "object",
				Properties: props,
				Required:   required,
			},
		})
	}

	// Append virtual approval tools — operator actions that resolve the
	// human_approval gate, so only declared supervisor agents may see/call
	// them. Everyone else resolves approvals via the loopback/admin HTTP API.
	if s.isSupervisorAgent() {
		mcpTools = append(mcpTools, MCPTool{
			Name:        "approval.resolve",
			Description: "Approve or deny a pending approval request",
			InputSchema: MCPSchema{
				Type: "object",
				Properties: map[string]MCPProp{
					"id":       {Type: "string", Description: "Approval ID (full or 8-char prefix)"},
					"decision": {Type: "string", Description: "Decision: approve or deny"},
				},
				Required: []string{"id", "decision"},
			},
		}, MCPTool{
			Name:        "approval.pending",
			Description: "List all pending approval requests",
			InputSchema: MCPSchema{
				Type:       "object",
				Properties: map[string]MCPProp{},
			},
		})
	}

	// grant.list is read-only — visible to everyone.
	mcpTools = append(mcpTools, MCPTool{
		Name:        "grant.list",
		Description: "List all active temporal grants",
		InputSchema: MCPSchema{
			Type:       "object",
			Properties: map[string]MCPProp{},
		},
	})

	// grant.create / grant.revoke mutate the governance plane. A grant
	// bypasses human_approval, so letting any agent mint its own grant is a
	// privilege-escalation hole (it would neutralise its own human_approval
	// rules). These are operator actions: reserved to declared supervisor
	// agents over MCP; everyone else uses the authenticated HTTP API.
	if s.isSupervisorAgent() {
		mcpTools = append(mcpTools, MCPTool{
			Name:        "grant.create",
			Description: "Create a temporal grant — temporarily allow a tool pattern without approval. Like sudo for agents. Supervisor/operator only.",
			InputSchema: MCPSchema{
				Type: "object",
				Properties: map[string]MCPProp{
					"agent":       {Type: "string", Description: "Agent glob the grant applies to (e.g. worker-*). Defaults to the calling agent."},
					"tools":       {Type: "string", Description: "Tool glob pattern (e.g. filesystem.write_*, gmail.*)"},
					"duration":    {Type: "string", Description: "Duration (e.g. 30m, 2h, 1h30m)"},
					"approval_id": {Type: "string", Description: "Optional: the approval this grant answers. Recorded so later calls can be traced back to it."},
					"trace_id":    {Type: "string", Description: "Optional: the call this grant answers. Becomes the parent of every call the grant authorizes."},
				},
				Required: []string{"tools", "duration"},
			},
		}, MCPTool{
			Name:        "grant.revoke",
			Description: "Revoke an active temporal grant. Supervisor/operator only.",
			InputSchema: MCPSchema{
				Type: "object",
				Properties: map[string]MCPProp{
					"id": {Type: "string", Description: "Grant ID (full or prefix)"},
				},
				Required: []string{"id"},
			},
		})
	}

	// Append virtual catalog tool
	mcpTools = append(mcpTools, MCPTool{
		Name:        "mesh.catalog",
		Description: "List all available tools grouped by source/category, with policy actions for the current agent",
		InputSchema: MCPSchema{
			Type: "object",
			Properties: map[string]MCPProp{
				"source": {Type: "string", Description: "Filter by source name (e.g. 'filesystem', 'git', 'gmail'). Omit to show all."},
			},
		},
	})

	// Everything above works on canonical names; clients get the public ones.
	names := s.Registry.PublicNames(virtualTools...)
	s.Registry.WarnPublicNames(names)
	for i := range mcpTools {
		mcpTools[i].Name = names.Public(mcpTools[i].Name)
	}

	return map[string]any{"tools": mcpTools}
}

func (s *Server) handleToolsCall(params map[string]any, tc trace.Context) (any, *rpcError) {
	start := time.Now()
	// The call's trace is fixed here, before anything is recorded or submitted:
	// the approval is persisted with it, and the backend is called within it.
	if tc.TraceID == "" {
		tc = trace.NewContext("", "")
	}
	calledAs, _ := params["name"].(string)
	arguments, _ := params["arguments"].(map[string]any)

	if calledAs == "" {
		return nil, &rpcError{Code: -32602, Message: "Missing tool name"}
	}

	// From here on the tool has its canonical name, whatever the client's
	// spelling: the policy, the traces and the approvals know no other.
	toolName, err := s.Registry.PublicNames(virtualTools...).Canonical(calledAs)
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: err.Error()}
	}

	// Virtual tools — handled before registry lookup, no policy evaluation
	switch toolName {
	case "approval.resolve":
		// Resolving an approval IS the human gate. Letting any agent call it
		// lets a constrained agent approve its own (or another's) pending
		// request — the twin of the grant.create self-escalation. Restrict to
		// declared supervisor agents; everyone else uses the HTTP admin API.
		if !s.isSupervisorAgent() {
			return nil, &rpcError{Code: -32601, Message: "approval.resolve is operator-only — not callable by this agent. Use the HTTP API or a declared supervisor agent."}
		}
		return s.handleApprovalResolve(arguments)
	case "approval.pending":
		if !s.isSupervisorAgent() {
			return nil, &rpcError{Code: -32601, Message: "approval.pending is operator-only — not callable by this agent. Use the HTTP API or a declared supervisor agent."}
		}
		return s.handleApprovalPending()
	case "grant.create":
		if !s.isSupervisorAgent() {
			return nil, &rpcError{Code: -32601, Message: "grant.create is operator-only — not callable by this agent. Use the HTTP API or a declared supervisor agent."}
		}
		return s.handleGrantCreate(arguments)
	case "grant.list":
		return s.handleGrantList()
	case "grant.revoke":
		if !s.isSupervisorAgent() {
			return nil, &rpcError{Code: -32601, Message: "grant.revoke is operator-only — not callable by this agent. Use the HTTP API or a declared supervisor agent."}
		}
		return s.handleGrantRevoke(arguments)
	case "mesh.catalog":
		return s.handleCatalog(arguments)
	}

	// Emergency stop: before the registry, the policy, the grants and the
	// approvals. The virtual tools above stay reachable so that a supervisor
	// can still read the state; none of them runs a tool.
	if s.Handler != nil {
		if hl := s.Handler.HaltFor(s.AgentID, s.SessionID); hl != nil {
			s.Handler.RecordHalted(hl, tc, s.SessionID, s.AgentID, s.UserID, toolName, arguments, start)
			return map[string]any{
				"content": []map[string]any{{"type": "text", "text": hl.Message()}},
				"isError": true,
			}, nil
		}
	}

	// Look up tool (with CLI fallback for dynamic dispatch)
	tool := s.Registry.Get(toolName)
	if tool == nil {
		tool = s.Registry.ResolveCLI(toolName)
	}
	if tool == nil {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool: %s", toolName)}
	}

	// Evaluate policy, then apply the tool's own floor (dynamic dispatchers only)
	decision := s.applyFloors(s.Policy.Evaluate(s.AgentID, toolName, arguments), tool)
	slog.Info("MCP policy evaluated",
		"agent", s.AgentID, "tool", toolName,
		"action", decision.Action, "rule", decision.Rule,
	)

	if decision.Action == "deny" {
		s.Traces.Record(trace.Entry{
			TraceID:       tc.TraceID,
			SpanID:        tc.SpanID,
			ParentSpanID:  tc.ParentSpanID,
			SessionID:     s.SessionID,
			ClientSession: s.ClientSession,
			AgentID:       s.AgentID,
			UserID:        s.UserID,
			Tool:          toolName,
			Params:        arguments,
			Policy:        "deny",
			PolicyRule:    decision.Rule,
			LatencyMs:     time.Since(start).Milliseconds(),
		})
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Policy denied: %s", decision.Reason)},
			},
		}, nil
	}

	// Check mem7 for past decisions (auto-approve routine patterns).
	// TryAutoResolveSafe skips auto-approve when the arguments carry an
	// injection — the MCP path is the highest-traffic codepath (Claude Code,
	// Cursor) and the most exposed to indirect prompt injection.
	if decision.Action == "human_approval" && s.Approvals != nil {
		if res := s.Approvals.TryAutoResolveSafe(s.AgentID, toolName, arguments); res != nil {
			slog.Info("mem7 auto-approve",
				"agent", s.AgentID, "tool", toolName, "reason", res.Reasoning)
			decision.Action = "allow"
			decision.Rule = "supervisor:mem7"
			decision.Reason = res.Reasoning
		}
	}

	if decision.Action == "human_approval" {
		entry := trace.Entry{
			TraceID:       tc.TraceID,
			SpanID:        tc.SpanID,
			ParentSpanID:  tc.ParentSpanID,
			SessionID:     s.SessionID,
			ClientSession: s.ClientSession,
			AgentID:       s.AgentID,
			UserID:        s.UserID,
			Tool:          toolName,
			Params:        arguments,
			Policy:        "human_approval",
			PolicyRule:    decision.Rule,
		}

		// Route per approval.channel: queue skips the TTY prompt entirely,
		// tty requires it (fail-closed), tty-fallback tries TTY then the queue.
		tryTTY, failClosed := approvalChannelAction(s.ApprovalChannel)

		var approved *bool
		var resolvedBy string
		if tryTTY {
			prompt := s.ttyPrompt
			if prompt == nil {
				prompt = s.promptTTY
			}
			approved, resolvedBy = prompt(toolName, arguments)
		}
		if approved != nil {
			s.Traces.Record(entry)
			if *approved {
				entry.ApprovalStatus = string(approval.StatusApproved)
				entry.ApprovedBy = resolvedBy
				s.Traces.Update(entry.TraceID, func(e *trace.Entry) {
					e.ApprovalStatus = string(approval.StatusApproved)
					e.ApprovedBy = resolvedBy
				})

				result, statusCode, err := s.Handler.ForwardAs(tool, arguments, tc, s.AgentID)
				inTok, outTok, tokSrc := resolveMCPTokens(toolName, arguments, result)
				s.Traces.Update(entry.TraceID, func(e *trace.Entry) {
					e.StatusCode = statusCode
					e.LatencyMs = time.Since(start).Milliseconds()
					e.EstimatedInputTokens = inTok
					e.EstimatedOutputTokens = outTok
					e.TokensSource = tokSrc
					if err != nil {
						e.Error = err.Error()
					}
				})
				if err != nil {
					return errorResult(fmt.Sprintf("Backend error: %s", err.Error())), nil
				}
				return toolResult(tool, result), nil
			}
			// Denied via TTY
			s.Traces.Update(entry.TraceID, func(e *trace.Entry) {
				e.ApprovalStatus = string(approval.StatusDenied)
				e.ApprovedBy = resolvedBy
			})
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "Approval denied by " + resolvedBy},
				},
			}, nil
		}

		// approval.channel: tty is fail-closed — no fallback when the TTY is unavailable.
		if failClosed {
			entry.ApprovalStatus = string(approval.StatusDenied)
			entry.ApprovedBy = "channel:tty-unavailable"
			s.Traces.Record(entry)
			slog.Warn("approval denied: channel is 'tty' but no TTY is available",
				"agent", s.AgentID, "tool", toolName)
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "Approval denied: approval.channel is 'tty' but no interactive terminal is available. " +
						"Use 'queue' or 'tty-fallback' for headless deployments."},
				},
			}, nil
		}

		// A human may already have approved exactly this call: the agent was
		// told to retry once it was approved. Run it once, on that approval.
		if s.Approvals != nil && !s.SupervisorMode {
			if pa := s.Approvals.ClaimApproved(s.AgentID, toolName, arguments, s.Approvals.Timeout()); pa != nil {
				entry.ApprovalID = pa.ID
				s.Traces.Record(entry)
				return s.handleResolution(pa, entry, approval.Resolution{
					Status: approval.StatusApproved, ResolvedBy: pa.ResolvedBy, ResolvedAt: pa.ResolvedAt,
				}, toolName, arguments)
			}
		}

		// No TTY available — block on approval store, resolve via HTTP API or mesh CLI
		if s.Approvals == nil {
			s.Traces.Record(entry)
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "This action requires human approval but no approval store is configured."},
				},
			}, nil
		}

		// A human refused exactly this call: the agent's retry learns it, once.
		if s.Approvals != nil && !s.SupervisorMode {
			if pa := s.Approvals.ClaimDenied(s.AgentID, toolName, arguments, s.Approvals.Timeout()); pa != nil {
				who := pa.ResolvedBy
				if who == "" {
					who = "a human"
				}
				return map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("Approval denied by %s for %s (id: %s): do not retry this call.", who, toolName, pa.ID[:8])},
					},
					"isError": true,
				}, nil
			}
		}

		// An agent waiting for the decision retries the same call: it meets the
		// approval it already opened, and the retry is neither a new request
		// in the queue nor a new trace line.
		if !s.SupervisorMode {
			if waiting := s.Approvals.FindPending(s.AgentID, toolName, arguments); waiting != nil {
				remaining := waiting.Remaining(s.Approvals.Timeout())
				return map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": approvalRequiredText(waiting.ID[:8], toolName, calledAs, int(remaining.Seconds()))},
					},
				}, nil
			}
		}

		// The trace ID goes in at creation, not by mutation afterwards: the
		// approval is persisted inside Submit, so a field set later never
		// reached SQLite and was lost on restart.
		pending := s.Approvals.SubmitWithTrace(s.AgentID, toolName, decision.Rule, arguments, "", entry.TraceID)
		entry.ApprovalID = pending.ID
		s.Traces.Record(entry)

		shortID := pending.ID[:8]

		if s.SupervisorMode {
			slog.Info("approval pending (supervisor will resolve)",
				"approval_id", shortID, "agent", s.AgentID, "tool", toolName)

			// Block until supervisor resolves — agent waits
			resolution := <-pending.Result
			return s.handleResolution(pending, entry, resolution, toolName, arguments)
		}

		// A short wait for an automatic decision: sup7 answers in about half a
		// second. Decided in time, the call runs in this request and the agent
		// never retries; the approval is claimed so a retry cannot run it again.
		wait := s.ApprovalWait // a server-level value (tests) wins over the store's
		if wait == 0 {
			wait = s.Approvals.Wait()
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case resolution := <-pending.Result:
				timer.Stop()
				if s.Approvals.Claim(pending.ID) {
					return s.handleResolution(pending, entry, resolution, toolName, arguments)
				}
			case <-timer.C:
			}
		}

		slog.Info("approval pending (non-blocking)",
			"approval_id", shortID, "agent", s.AgentID, "tool", toolName,
			"resolve_via", "mesh approve "+shortID)

		// Non-blocking: return at once; a human approves out of band and the
		// agent's retry of the same call runs (ClaimApproved above).
		remaining := pending.Remaining(s.Approvals.Timeout())
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": approvalRequiredText(shortID, toolName, calledAs, int(remaining.Seconds()))},
			},
		}, nil
	}

	// Forward to backend
	result, statusCode, err := s.Handler.ForwardAs(tool, arguments, tc, s.AgentID)
	inTok, outTok, tokSrc := resolveMCPTokens(toolName, arguments, result)

	// Trace
	entry := trace.Entry{
		TraceID:               tc.TraceID,
		SpanID:                tc.SpanID,
		ParentSpanID:          tc.ParentSpanID,
		SessionID:             s.SessionID,
		ClientSession:         s.ClientSession,
		AgentID:               s.AgentID,
		UserID:                s.UserID,
		Tool:                  toolName,
		Params:                arguments,
		Policy:                "allow",
		PolicyRule:            decision.Rule,
		StatusCode:            statusCode,
		LatencyMs:             time.Since(start).Milliseconds(),
		EstimatedInputTokens:  inTok,
		EstimatedOutputTokens: outTok,
		TokensSource:          tokSrc,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	s.Traces.Record(entry)

	if err != nil {
		return errorResult(fmt.Sprintf("Backend error: %s", err.Error())), nil
	}

	return toolResult(tool, result), nil
}

func (s *Server) handleApprovalResolve(args map[string]any) (any, *rpcError) {
	id, _ := args["id"].(string)
	decision, _ := args["decision"].(string)

	if id == "" {
		return nil, &rpcError{Code: -32602, Message: "Missing 'id' parameter"}
	}
	if decision != "approve" && decision != "deny" {
		return nil, &rpcError{Code: -32602, Message: "Invalid 'decision': must be 'approve' or 'deny'"}
	}

	if s.Approvals == nil {
		return nil, &rpcError{Code: -32000, Message: "No approval store configured"}
	}

	pa := s.Approvals.Get(id)
	if pa == nil {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("Approval not found: %s", id)}
	}

	resolvedBy := "mcp:" + s.AgentID

	if decision == "deny" {
		if err := s.Approvals.Deny(id, resolvedBy); err != nil {
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": fmt.Sprintf("Cannot resolve: %s", err.Error())},
				},
			}, nil
		}
		if pa.TraceID != "" {
			s.Traces.Update(pa.TraceID, func(e *trace.Entry) {
				e.ApprovalStatus = string(approval.StatusDenied)
				e.ApprovedBy = resolvedBy
				e.ApprovalMs = time.Since(pa.CreatedAt).Milliseconds()
			})
		}
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Denied. Tool %s was not executed.", pa.Tool)},
			},
		}, nil
	}

	// Approve: resolve then replay the original tool call
	if err := s.Approvals.Approve(id, resolvedBy); err != nil {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Cannot resolve: %s", err.Error())},
			},
		}, nil
	}

	tool := s.Registry.Get(pa.Tool)
	if tool == nil {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Approved but tool %s no longer exists in registry.", pa.Tool)},
			},
		}, nil
	}

	result, statusCode, err := s.Handler.ForwardAs(tool, pa.Params, trace.Context{}, pa.AgentID)
	if pa.TraceID != "" {
		s.Traces.Update(pa.TraceID, func(e *trace.Entry) {
			e.ApprovalStatus = string(approval.StatusApproved)
			e.ApprovedBy = resolvedBy
			e.ApprovalMs = time.Since(pa.CreatedAt).Milliseconds()
			e.StatusCode = statusCode
			e.EstimatedInputTokens = trace.EstimateTokens(pa.Params)
			e.EstimatedOutputTokens = trace.EstimateTokens(result)
			if err != nil {
				e.Error = err.Error()
			}
		})
	}

	if err != nil {
		return errorResult(fmt.Sprintf("Approved but backend error: %s", err.Error())), nil
	}

	return toolResult(tool, result), nil
}

// handleResolution processes a supervisor's resolution — replays the tool call if approved.
func (s *Server) handleResolution(
	pending *approval.PendingApproval,
	entry trace.Entry,
	resolution approval.Resolution,
	toolName string,
	arguments map[string]any,
) (any, *rpcError) {
	s.Traces.Update(entry.TraceID, func(e *trace.Entry) {
		e.ApprovalStatus = string(resolution.Status)
		e.ApprovedBy = resolution.ResolvedBy
		e.ApprovalMs = time.Since(pending.CreatedAt).Milliseconds()
		e.SupervisorReasoning = resolution.Reasoning
		e.SupervisorConfidence = resolution.Confidence
	})

	switch resolution.Status {
	case approval.StatusApproved:
		tool := s.Registry.Get(toolName)
		if tool == nil {
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": fmt.Sprintf("Approved by supervisor but tool %s no longer exists.", toolName)},
				},
			}, nil
		}
		result, statusCode, err := s.Handler.ForwardAs(tool, arguments, trace.Context{TraceID: entry.TraceID}, s.AgentID)
		s.Traces.Update(entry.TraceID, func(e *trace.Entry) {
			e.StatusCode = statusCode
			e.LatencyMs = time.Since(pending.CreatedAt).Milliseconds()
			e.EstimatedInputTokens = trace.EstimateTokens(arguments)
			e.EstimatedOutputTokens = trace.EstimateTokens(result)
			if err != nil {
				e.Error = err.Error()
			}
		})
		if err != nil {
			return errorResult(fmt.Sprintf("Approved by supervisor but backend error: %s", err.Error())), nil
		}
		return toolResult(tool, result), nil

	case approval.StatusDenied:
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Denied by supervisor: %s", resolution.Reasoning)},
			},
		}, nil

	case approval.StatusTimeout:
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "Approval timed out — no supervisor or human resolved it."},
			},
		}, nil
	}

	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": fmt.Sprintf("Unexpected approval status: %s", resolution.Status)},
		},
	}, nil
}

func (s *Server) handleApprovalPending() (any, *rpcError) {
	if s.Approvals == nil {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "No approval store configured."},
			},
		}, nil
	}

	pending := s.Approvals.ListPending()
	if len(pending) == 0 {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "No pending approvals."},
			},
		}, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Pending approvals (%d):\n", len(pending))
	for _, pa := range pending {
		age := time.Since(pa.CreatedAt).Truncate(time.Second)
		fmt.Fprintf(&sb, "- ID: %s  tool: %s  agent: %s  age: %s\n", pa.ID[:8], pa.Tool, pa.AgentID, age)
	}
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": sb.String()},
		},
	}, nil
}

func (s *Server) handleGrantCreate(args map[string]any) (any, *rpcError) {
	if s.Handler == nil || s.Handler.Grants == nil {
		return nil, &rpcError{Code: -32603, Message: "Grant store not configured"}
	}
	tools, _ := args["tools"].(string)
	duration, _ := args["duration"].(string)
	if tools == "" || duration == "" {
		return nil, &rpcError{Code: -32602, Message: "tools and duration are required"}
	}
	dur, err := time.ParseDuration(duration)
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid duration: " + err.Error()}
	}
	const maxGrantDuration = 24 * time.Hour
	if dur > maxGrantDuration {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("duration exceeds maximum (%s)", maxGrantDuration)}
	}
	// Operators may grant on behalf of another agent; default to themselves.
	targetAgent, _ := args["agent"].(string)
	if targetAgent == "" {
		targetAgent = s.AgentID
	}
	// Origin is optional: a supervisor that knows which approval it is acting on
	// records it, and the chain stays walkable. One that does not still gets its
	// grant — the mesh records justification, it does not demand it.
	approvalID, _ := args["approval_id"].(string)
	originTraceID, _ := args["trace_id"].(string)

	g := s.Handler.Grants.AddWithOrigin(targetAgent, tools, "mcp:"+s.AgentID, dur, grant.Origin{
		ApprovalID: approvalID,
		TraceID:    originTraceID,
	})
	slog.Info("grant created via MCP",
		"id", g.ID, "agent", g.Agent, "tools", g.Tools, "duration", duration,
		"approval_id", approvalID, "origin_trace", originTraceID)
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": fmt.Sprintf("Grant created: %s\n  agent: %s\n  tools: %s\n  expires: %s\n  remaining: %s",
				g.ID, g.Agent, g.Tools, g.ExpiresAt.Format(time.RFC3339), g.Remaining().Truncate(time.Second))},
		},
	}, nil
}

func (s *Server) handleGrantList() (any, *rpcError) {
	if s.Handler == nil || s.Handler.Grants == nil {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "No grant store configured."},
			},
		}, nil
	}
	// An agent sees the grants that apply to it; which other agent holds a
	// grant right now is the operator's business (supervisors see all).
	var grants []*grant.Grant
	for _, g := range s.Handler.Grants.List() {
		if s.isSupervisorAgent() || match.Glob(g.Agent, s.AgentID) {
			grants = append(grants, g)
		}
	}
	if len(grants) == 0 {
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "No active grants."},
			},
		}, nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Active grants (%d):\n", len(grants))
	for _, g := range grants {
		fmt.Fprintf(&sb, "- ID: %s  tools: %s  agent: %s  remaining: %s\n",
			g.ID[:8], g.Tools, g.Agent, g.Remaining().Truncate(time.Second))
	}
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": sb.String()},
		},
	}, nil
}

func (s *Server) handleGrantRevoke(args map[string]any) (any, *rpcError) {
	if s.Handler == nil || s.Handler.Grants == nil {
		return nil, &rpcError{Code: -32603, Message: "Grant store not configured"}
	}
	id, _ := args["id"].(string)
	if id == "" {
		return nil, &rpcError{Code: -32602, Message: "id is required"}
	}
	if !s.Handler.Grants.Revoke(id) {
		return nil, &rpcError{Code: -32602, Message: "grant not found: " + id}
	}
	slog.Info("grant revoked via MCP", "id", id)
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": "Grant revoked: " + id},
		},
	}, nil
}

func (s *Server) handleCatalog(args map[string]any) (any, *rpcError) {
	sourceFilter, _ := args["source"].(string)
	sourceFilter = strings.ToLower(sourceFilter)

	groups := make(map[string]*catalogGroup)
	supervisor := s.isSupervisorAgent()

	// Registry tools
	for _, t := range s.Registry.All() {
		var groupKey, sourceType string
		switch t.Source {
		case "mcp":
			groupKey = t.MCPServer
			sourceType = "mcp"
		case "cli":
			if i := strings.IndexByte(t.Name, '.'); i > 0 {
				groupKey = t.Name[:i]
			} else {
				groupKey = t.Name
			}
			sourceType = "cli"
		default:
			groupKey = "openapi"
			sourceType = "openapi"
		}

		if sourceFilter != "" && strings.ToLower(groupKey) != sourceFilter {
			continue
		}
		// The catalogue maps what this agent can reach. A tool it can never
		// call stays out, whatever hide_denied says: listing it would hand
		// an injected agent the map of what is kept from it.
		if !supervisor && s.alwaysDenied(t) {
			continue
		}

		action := s.applyFloors(s.Policy.Evaluate(s.AgentID, t.Name, nil), t).Action

		g, ok := groups[groupKey]
		if !ok {
			g = &catalogGroup{Source: sourceType}
			groups[groupKey] = g
		}
		g.Tools = append(g.Tools, catalogEntry{
			Name:        t.Name,
			Description: t.Description,
			Action:      action,
		})
	}

	// Virtual tools (mesh group)
	if sourceFilter == "" || sourceFilter == "mesh" {
		g := &catalogGroup{Source: "virtual", Tools: []catalogEntry{
			{Name: "grant.list", Description: "List the active temporal grants that apply to this agent", Action: "allow"},
			{Name: "mesh.catalog", Description: "This tool", Action: "allow"},
		}}
		// Operator-only tools are listed only to those who may call them.
		if supervisor {
			g.Tools = append(g.Tools,
				catalogEntry{Name: "approval.resolve", Description: "Approve or deny a pending approval request", Action: "allow"},
				catalogEntry{Name: "approval.pending", Description: "List all pending approval requests", Action: "allow"},
				catalogEntry{Name: "grant.create", Description: "Create a temporal grant", Action: "allow"},
				catalogEntry{Name: "grant.revoke", Description: "Revoke an active temporal grant", Action: "allow"},
			)
		}
		groups["mesh"] = g
	}

	// Runtime details (command lines with their arguments, upstream URLs,
	// binary paths) describe the deployment, not what an agent may do:
	// paths to credential files, internal hosts. Supervisors only.
	if !supervisor {
		return catalogResult(groups), nil
	}

	// Enrich MCP groups with runtime info from manager
	if s.MCPManager != nil {
		for _, client := range s.MCPManager.All() {
			g, ok := groups[client.Name]
			if !ok {
				continue
			}
			switch client.Transport {
			case "stdio":
				g.Runtime = client.Command + " " + strings.Join(client.Args, " ")
			case "sse", "streamable-http":
				g.Runtime = client.URL
			}
		}
	}

	// Enrich CLI groups with binary path
	for key, g := range groups {
		if g.Source == "cli" && len(g.Tools) > 0 {
			// Get CLIMeta from first tool in group
			if t := s.Registry.Get(g.Tools[0].Name); t != nil && t.CLIMeta != nil {
				g.Runtime = t.CLIMeta.Bin
			} else if t := s.Registry.Get(key + ".__dispatch"); t != nil && t.CLIMeta != nil {
				g.Runtime = t.CLIMeta.Bin
			}
		}
	}

	return catalogResult(groups), nil
}

type catalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Action      string `json:"action"`
}

type catalogGroup struct {
	Source  string         `json:"source"`
	Runtime string         `json:"runtime,omitempty"`
	Count   int            `json:"count"`
	Tools   []catalogEntry `json:"tools"`
}

// catalogResult sorts the groups and their tools and renders the catalogue.
func catalogResult(groups map[string]*catalogGroup) map[string]any {
	totalTools := 0
	for _, g := range groups {
		sort.Slice(g.Tools, func(i, j int) bool { return g.Tools[i].Name < g.Tools[j].Name })
		g.Count = len(g.Tools)
		totalTools += g.Count
	}
	result := map[string]any{
		"summary": fmt.Sprintf("%d tools across %d sources", totalTools, len(groups)),
		"groups":  groups,
	}
	out, _ := json.MarshalIndent(result, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(out)},
		},
	}
}

func (s *Server) writeResponse(w io.Writer, resp rpcResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		slog.Error("MCP server: failed to marshal response", "error", err)
		return
	}
	if _, err := fmt.Fprintf(w, "%s\n", data); err != nil {
		slog.Error("MCP server: failed to write response", "error", err)
	}
}

// promptTTY tries to prompt the user directly via /dev/tty.
// Returns (approved *bool, resolvedBy string). If TTY is unavailable, returns (nil, "").
func (s *Server) promptTTY(toolName string, params map[string]any) (*bool, string) {
	if runtime.GOOS == "windows" {
		return nil, ""
	}

	// Skip TTY prompt when stdin is a pipe (MCP stdio mode via Claude Code / agent).
	// The TTY would open the mesh7 terminal, not the caller's terminal,
	// causing an invisible blocking prompt.
	if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
		slog.Debug("stdin is a pipe, skipping TTY prompt — use HTTP API or mesh CLI to approve")
		return nil, ""
	}

	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		slog.Debug("TTY not available, falling back to approval store", "error", err)
		return nil, ""
	}
	defer tty.Close()

	// Display approval prompt
	fmt.Fprintf(tty, "\n\033[1;33m>> APPROVAL REQUIRED\033[0m\n")
	fmt.Fprintf(tty, "   agent: %s\n", s.AgentID)
	fmt.Fprintf(tty, "   tool:  %s\n", toolName)
	for k, v := range params {
		str := fmt.Sprintf("%v", v)
		if len(str) > 80 {
			str = str[:80] + "..."
		}
		fmt.Fprintf(tty, "   %s: %s\n", k, str)
	}
	fmt.Fprintf(tty, "\n   \033[1m[a]pprove / [d]eny ?\033[0m ")

	// Read response
	reader := bufio.NewReader(tty)
	line, _ := reader.ReadString('\n')
	input := strings.TrimSpace(strings.ToLower(line))

	resolvedBy := "tty:" + os.Getenv("USER")
	switch input {
	case "a", "approve":
		fmt.Fprintf(tty, "   \033[32mApproved\033[0m\n\n")
		approved := true
		return &approved, resolvedBy
	default:
		fmt.Fprintf(tty, "   \033[31mDenied\033[0m\n\n")
		approved := false
		return &approved, resolvedBy
	}
}

func (s *Server) writeError(w io.Writer, id any, code int, msg string) {
	resp := rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}
	s.writeResponse(w, resp)
}

// resolveMCPTokens returns real provider token counts when the tool is a known
// LLM endpoint, otherwise the chars/4 estimate. The third return value is
// "real" or "estimate".
func resolveMCPTokens(toolName string, params map[string]any, result any) (int, int, string) {
	if in, out, ok := trace.ExtractLLMTokens(toolName, result); ok {
		return in, out, "real"
	}
	return trace.EstimateTokens(params), trace.EstimateTokens(result), "estimate"
}
