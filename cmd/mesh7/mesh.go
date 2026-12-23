package main

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/KTCrisis/flux7-mesh/pin"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/KTCrisis/flux7-mesh/approval"
	"github.com/KTCrisis/flux7-mesh/auth"
	"github.com/KTCrisis/flux7-mesh/config"
	meshexec "github.com/KTCrisis/flux7-mesh/exec"
	"github.com/KTCrisis/flux7-mesh/grant"
	"github.com/KTCrisis/flux7-mesh/halt"
	"github.com/KTCrisis/flux7-mesh/mcp"
	"github.com/KTCrisis/flux7-mesh/policy"
	"github.com/KTCrisis/flux7-mesh/proxy"
	"github.com/KTCrisis/flux7-mesh/ratelimit"
	"github.com/KTCrisis/flux7-mesh/registry"
	"github.com/KTCrisis/flux7-mesh/storage"
	"github.com/KTCrisis/flux7-mesh/trace"
)

type meshState struct {
	cfg        *config.Config
	reg        *registry.Registry
	pol        *policy.Engine
	traces     *trace.Store
	approvals  *approval.Store
	grants     *grant.Store
	pins       *pin.Store // nil unless pin_tools
	handler    *proxy.Handler
	mcpManager *mcp.Manager
	upstreams  *upstreams
	mcpHTTP    *mcp.HTTPHandler
	closers    []func()
}

func (m *meshState) Close() {
	for i := len(m.closers) - 1; i >= 0; i-- {
		m.closers[i]()
	}
}

func initMesh(configPath string, portOverride int, specURL, backendURL string) (*meshState, error) {
	m := &meshState{}

	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, fmt.Errorf("load config %s: %w", configPath, err)
	}
	m.cfg = cfg
	slog.Info("config loaded", "policies", len(cfg.Policies))

	if portOverride > 0 {
		cfg.Port = portOverride
	}

	// Registry
	m.reg = registry.New()
	if specURL != "" {
		slog.Info("loading OpenAPI spec", "url", specURL)
		if err := m.reg.LoadOpenAPI(specURL, backendURL, nil); err != nil {
			return nil, fmt.Errorf("load OpenAPI spec: %w", err)
		}
		slog.Info("registry loaded", "tools", len(m.reg.All()))
	}
	for _, oa := range cfg.OpenAPIs {
		if oa.URL != "" {
			slog.Info("loading OpenAPI spec from config", "url", oa.URL)
			if err := m.reg.LoadOpenAPI(oa.URL, oa.BackendURL, nil); err != nil {
				return nil, fmt.Errorf("load OpenAPI %s: %w", oa.URL, err)
			}
		} else {
			slog.Info("loading OpenAPI spec from file", "file", oa.File)
			if err := m.reg.LoadOpenAPIFile(oa.File, oa.BackendURL); err != nil {
				return nil, fmt.Errorf("load OpenAPI %s: %w", oa.File, err)
			}
		}
		slog.Info("OpenAPI tools loaded", "tools", len(m.reg.All()))
	}

	// Policy engine
	m.pol = policy.NewEngine(cfg.Policies)
	slog.Info("policy engine ready", "policies", len(cfg.Policies))

	// Trace store
	if cfg.TraceFile != "" {
		m.traces, err = trace.NewPersistentStore(10000, cfg.TraceFile)
		if err != nil {
			return nil, fmt.Errorf("open trace file %s: %w", cfg.TraceFile, err)
		}
		// MESH_TRACE_KEY turns the trace hash chain into an HMAC chain:
		// without the key, nobody can rewrite the file and recompute it.
		if k := os.Getenv("MESH_TRACE_KEY"); k != "" {
			m.traces.SetKey([]byte(k))
		}
		// The head hash in the service log is an anchor outside the file:
		// it is what reveals a truncated tail.
		logHead := func(msg string) {
			seq, head := m.traces.Head()
			slog.Info(msg, "file", cfg.TraceFile, "seq", seq, "head", head, "hmac", os.Getenv("MESH_TRACE_KEY") != "")
		}
		m.closers = append(m.closers, func() { logHead("trace chain closed"); m.traces.Close() })
		logHead("trace store ready")
	} else {
		m.traces = trace.NewStore(10000)
		slog.Info("trace store ready", "mode", "in-memory")
	}

	// OTEL exporter
	if cfg.OTELEndpoint != "" {
		otelExp := trace.NewOTELExporterWithOptions(cfg.OTELEndpoint, trace.OTELOptions{
			Headers:            cfg.OTELHeaders,
			CACert:             cfg.OTELCACert,
			InsecureSkipVerify: cfg.OTELInsecureSkipVerify,
		})
		m.traces.OTEL = otelExp
		m.closers = append(m.closers, func() { otelExp.Close() })
		// Header names only: a value may be a bearer token.
		names := make([]string, 0, len(cfg.OTELHeaders))
		for k := range cfg.OTELHeaders {
			names = append(names, k)
		}
		slog.Info("OTEL exporter ready", "endpoint", cfg.OTELEndpoint, "headers", names, "ca_cert", cfg.OTELCACert != "", "insecure_skip_verify", cfg.OTELInsecureSkipVerify)
	}

	// Approval store
	approvalTimeout := time.Duration(cfg.Approval.TimeoutSeconds) * time.Second
	m.approvals = approval.NewStore(approvalTimeout)
	m.approvals.Notifier = approval.NewNotifier(cfg.Approval.NotifyURL)
	if cfg.Approval.NotifyURL != "" {
		slog.Info("approval notify webhook configured", "url", cfg.Approval.NotifyURL)
	}
	if cfg.Memory.URL != "" {
		m.approvals.MemoryWriter = approval.NewMemoryWriter(cfg.Memory.URL, cfg.Memory.Token)
		slog.Info("memory writer configured — decisions will be persisted", "url", cfg.Memory.URL)
		// the reader also serves the precedents view: created whenever mem7 is set,
		// auto-approval itself is a runtime setting (store.Settings)
		m.approvals.MemoryReader = approval.NewMemoryReader(cfg.Memory.URL, cfg.Memory.Token, cfg.Supervisor.GetMinApprovals())
		store := m.approvals
		// precedents approve reads through named tools only (registry.Classify),
		// unless auto_approve_writes; writes, generic tools and unknown access go
		// to the supervisor
		m.approvals.AutoApprovable = func(tool string) bool {
			if store.Settings().AutoApproveWrites {
				return true
			}
			t := m.reg.Get(tool)
			if t == nil {
				return false
			}
			c := registry.Classify(t)
			return c.Family == registry.FamilyNamed && c.Access == registry.AccessRead
		}
		slog.Info("memory reader configured — auto-approve from past decisions",
			"url", cfg.Memory.URL, "enabled", cfg.Supervisor.IsAutoApproveEnabled(),
			"min_approvals", cfg.Supervisor.GetMinApprovals(), "writes", cfg.Supervisor.AutoApproveWrites)
	}
	m.approvals.Apply(approval.Settings{
		TimeoutSeconds:    cfg.Approval.TimeoutSeconds,
		WaitSeconds:       cfg.Approval.WaitSeconds,
		AutoApprove:       cfg.Supervisor.IsAutoApproveEnabled() && cfg.Memory.URL != "",
		MinApprovals:      cfg.Supervisor.GetMinApprovals(),
		AutoApproveWrites: cfg.Supervisor.AutoApproveWrites,
	})
	slog.Info("approval store ready", "timeout", approvalTimeout)
	if cfg.Supervisor.IsEnabled() {
		slog.Info("supervisor mode enabled — approval.resolve hidden from agents")
	}

	// Grant store
	m.grants = grant.NewStore()

	// Durable storage (SQLite)
	var stateDB *sql.DB
	if cfg.StoragePath != "" {
		var err error
		stateDB, err = storage.Open(cfg.StoragePath)
		if err != nil {
			return nil, fmt.Errorf("open state database %s: %w", cfg.StoragePath, err)
		}
		m.closers = append(m.closers, func() { stateDB.Close() })
		m.approvals.SetDB(stateDB)
		m.grants.SetDB(stateDB)
		if n, err := m.approvals.LoadAll(); err != nil {
			slog.Error("failed to load approvals", "error", err)
		} else if n > 0 {
			slog.Info("approvals restored from disk", "count", n)
		}
		if n, err := m.grants.LoadAll(); err != nil {
			slog.Error("failed to load grants", "error", err)
		} else if n > 0 {
			slog.Info("grants restored from disk", "count", n)
		}
		slog.Info("durable state ready", "path", cfg.StoragePath)
	}

	// Catalogue pinning: fingerprints of upstream MCP tools, kept with the
	// rest of the durable state so trust on first use happens once.
	if cfg.PinTools {
		if stateDB == nil {
			slog.Warn("pin_tools without storage_path: pins live in memory and are re-trusted at every start")
		}
		pins, err := pin.NewStore(stateDB)
		if err != nil {
			return nil, fmt.Errorf("tool pins: %w", err)
		}
		m.pins = pins
	}

	// Rate limiter
	limiter := ratelimit.New()
	for _, p := range cfg.Policies {
		if p.RateLimit != nil {
			limiter.SetLimit(p.Name, ratelimit.Limit{
				MaxPerMinute: p.RateLimit.MaxPerMinute,
				MaxTotal:     p.RateLimit.MaxTotal,
			})
			slog.Info("rate limit configured", "policy", p.Name,
				"max_per_minute", p.RateLimit.MaxPerMinute,
				"max_total", p.RateLimit.MaxTotal)
		}
	}

	// CLI tools
	if len(cfg.CLITools) > 0 {
		m.reg.LoadCLI(cfg.CLITools)
		for _, ct := range cfg.CLITools {
			mode := "simple"
			if ct.Strict {
				mode = "strict"
			} else if len(ct.Commands) > 0 {
				mode = "fine-tuned"
			}
			slog.Info("CLI tool registered", "name", ct.Name, "bin", ct.Bin, "mode", mode, "commands", len(ct.Commands))
		}
	}

	// Handler
	m.handler = proxy.NewHandler(m.reg, m.pol, m.traces)
	m.handler.Approvals = m.approvals
	m.handler.RateLimiter = limiter
	m.handler.Grants = m.grants
	m.handler.Pins = m.pins
	// Emergency stop: always on. Shared through the state database when there
	// is one, so every mesh7 process honours a stop; in memory otherwise.
	halts, err := halt.NewStore(stateDB)
	if err != nil {
		return nil, fmt.Errorf("halts: %w", err)
	}
	if active := halts.Active(); len(active) > 0 {
		slog.Warn("emergency stop in force", "count", len(active), "first", active[0].Describe())
	}
	m.handler.Halts = halts
	m.handler.SupervisorCfg = cfg.Supervisor
	m.handler.Version = version
	m.handler.ConfigID = configID(configPath)
	m.handler.Commit = commit
	m.handler.BuildDate = date
	if len(cfg.CLITools) > 0 {
		m.handler.CLIRunner = &meshexec.Runner{MaxOutputBytes: 1 << 20}
	}

	// JWT auth (optional)
	if cfg.Auth.JWT != nil {
		jwtValidator, err := auth.NewValidator(cfg.Auth.JWT)
		if err != nil {
			return nil, fmt.Errorf("jwt auth: %w", err)
		}
		m.handler.JWTValidator = jwtValidator
		m.handler.AllowLegacyAgent = cfg.Auth.JWT.AllowLegacy
		if cfg.Auth.JWT.AllowLegacy {
			slog.Warn("JWT auth enabled but legacy 'agent:' identity bypass is ON — agents can spoof identity", "jwks_url", cfg.Auth.JWT.JWKSURL)
		} else {
			slog.Info("JWT auth enabled (strict — legacy 'agent:' bypass off)", "jwks_url", cfg.Auth.JWT.JWKSURL)
		}
	}

	// Control-plane auth.
	adminToken, writesOnly, err := adminAuth(cfg.Auth)
	if err != nil {
		return nil, err
	}
	m.handler.AdminToken = adminToken
	m.handler.AdminWritesOnly = writesOnly
	m.handler.RequireAuth = cfg.Auth.RequireAuthentication
	if adminToken != "" && m.handler.AdminWritesOnly {
		slog.Info("control plane: admin token required to change anything; loopback reads stay open")
	} else if adminToken != "" {
		slog.Info("control plane: admin token required")
	} else {
		slog.Info("control plane: no admin token — restricted to loopback callers")
	}

	// Upstream MCP servers. The manager exists even with none declared, so a
	// server added to the config later can be connected without a restart.
	m.mcpManager = mcp.NewManager()
	m.handler.MCPForwarder = m.mcpManager
	m.upstreams = newUpstreams(m.mcpManager, m.reg, m.pins)
	if configPath != "" {
		m.upstreams.load = func() ([]config.MCPServerConfig, error) {
			c, err := config.Load(configPath)
			if err != nil {
				return nil, err
			}
			return c.MCPServers, nil
		}
	}
	m.handler.Upstreams = m.upstreams
	m.closers = append(m.closers, m.upstreams.Close)
	accepted, err := newAcceptedStore(stateDB)
	if err != nil {
		return nil, fmt.Errorf("accepted upstreams: %w", err)
	}
	m.upstreams.accepted = accepted
	if !accepted.persistent() && len(cfg.MCPServers) > 0 {
		slog.Warn("no storage_path: accepted upstream declarations are not remembered, every start trusts the config file as it is")
	}
	if len(cfg.MCPServers) > 0 {
		held, err := m.upstreams.StartDeclared(cfg.MCPServers)
		if err != nil {
			return nil, fmt.Errorf("mcp_servers: %w", err)
		}
		slog.Info("MCP upstream servers connected", "count", len(m.mcpManager.All()))
		if len(held) > 0 {
			slog.Warn("upstream declarations not accepted: held, nothing was started for them", "held", held,
				"accept", "mesh7 upstream accept <name>")
			m.traces.Record(trace.Entry{
				TraceID:    trace.NewID(),
				AgentID:    "config-file",
				Tool:       "mesh.upstream_file_change",
				Params:     map[string]any{"held": held, "at": "start"},
				Policy:     "human_approval",
				PolicyRule: "upstream-declaration",
				StatusCode: 202,
				Timestamp:  time.Now().UTC(),
			})
		}
	}

	// MCP Streamable HTTP handler
	m.mcpHTTP = mcp.NewHTTPHandler(m.reg, m.pol, m.traces, m.approvals, m.handler, m.mcpManager, cfg.Supervisor.IsEnabled(), cfg.Supervisor.SupervisorAgents, cfg.Approval.Channel)
	m.mcpHTTP.JWTValidator = m.handler.JWTValidator
	m.mcpHTTP.HideDenied = cfg.HideDeniedTools
	m.mcpHTTP.AllowLegacyAgent = m.handler.AllowLegacyAgent
	m.mcpHTTP.RequireAuth = m.handler.RequireAuth
	m.handler.MCPHTTPHandler = m.mcpHTTP

	// Policy hot-reload watcher
	applyPolicies := func(policies []config.Policy) {
		m.pol.Reload(policies)
		newLimits := make(map[string]ratelimit.Limit)
		for _, p := range policies {
			if p.RateLimit != nil {
				newLimits[p.Name] = ratelimit.Limit{
					MaxPerMinute: p.RateLimit.MaxPerMinute,
					MaxTotal:     p.RateLimit.MaxTotal,
				}
			}
		}
		limiter.ReplaceLimits(newLimits)
		logSelfWrite(cfg, policies, configPath)
	}
	logSelfWrite(cfg, cfg.Policies, configPath)
	// The control plane edits policy files through the same path a hand edit
	// takes: validated as a whole, then applied like a hot reload.
	if _, dir, err := config.LoadPolicies(configPath); err == nil && dir != "" {
		m.handler.PolicyEditing = &proxy.PolicyEditing{ConfigPath: configPath, Dir: dir, Reload: applyPolicies}
	}
	if configPath != "" {
		// approval knobs edited from the console, written back to the config file
		m.handler.ApprovalSettings = &proxy.ApprovalSettingsEditing{ConfigPath: configPath}
	}
	policyWatcher, err := policy.NewWatcher(configPath, applyPolicies)
	if err != nil {
		slog.Warn("policy hot-reload disabled", "error", err)
	} else {
		// the same watcher tells when the config file itself changed: the
		// declared upstreams are compared and only the changed ones touched
		policyWatcher.OnConfigChange = func() {
			res, err := m.upstreams.Reload()
			if err != nil {
				slog.Error("upstream hot-reload failed, keeping current upstreams", "error", err)
				return
			}
			// A declaration that appeared or changed in the file is evidence
			// worth keeping, whoever wrote it: it goes in the trace chain.
			if d, ok := res.(UpstreamDiff); ok && (len(d.newlyHeld) > 0 || len(d.Removed) > 0) {
				m.traces.Record(trace.Entry{
					TraceID:    trace.NewID(),
					AgentID:    "config-file",
					Tool:       "mesh.upstream_file_change",
					Params:     map[string]any{"held": d.newlyHeld, "removed": d.Removed},
					Policy:     "human_approval",
					PolicyRule: "upstream-declaration",
					StatusCode: 202,
					Timestamp:  time.Now().UTC(),
				})
			}
		}
		m.closers = append(m.closers, func() { policyWatcher.Close() })
		slog.Info("policy hot-reload enabled", "config", configPath)
	}

	return m, nil
}

func (m *meshState) ServeHTTP() error {
	addr := m.cfg.ListenAddr()
	base := m.cfg.LocalURL()
	slog.Info("mesh7 daemon listening", "addr", addr, "version", version)
	if m.cfg.ListensEverywhere() {
		slog.Warn("listening on every network interface: set `host: 127.0.0.1` to keep the mesh on this machine, or `host: 0.0.0.0` to say this is intended")
	}
	slog.Info("endpoints",
		"tool_call", "POST "+base+"/tool/{name}",
		"list_tools", "GET  "+base+"/tools",
		"mcp_http", "POST "+base+"/mcp",
		"approvals", "GET  "+base+"/approvals",
		"mcp_servers", "GET  "+base+"/mcp-servers",
		"traces", "GET  "+base+"/traces",
		"otel_traces", "GET  "+base+"/otel-traces",
		"health", "GET  "+base+"/health",
		"version", "GET  "+base+"/version",
	)

	srv := &http.Server{Addr: addr, Handler: m.handler}
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		slog.Info("shutting down...")
		m.upstreams.Close()
		srv.Shutdown(context.Background())
	}()

	if m.cfg.TLS.Enabled() {
		slog.Info("TLS enabled", "cert", m.cfg.TLS.CertFile)
		err := srv.ListenAndServeTLS(m.cfg.TLS.CertFile, m.cfg.TLS.KeyFile)
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}

	// Plaintext listener. The recommended posture terminates TLS at an ingress
	// or service mesh; warn so this is a conscious choice, not a silent gap.
	slog.Warn("serving plaintext (no TLS) — terminate TLS at your ingress, or set tls.cert_file/tls.key_file for standalone; do not expose this port directly")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// adminAuth reads the control-plane token and its scope. MESH_ADMIN_TOKEN
// overrides admin_token, which overrides admin_token_file (first line,
// trimmed). The scope is "all" (default) or "writes".
func adminAuth(a config.AuthConfig) (token string, writesOnly bool, err error) {
	token = a.AdminToken
	if token == "" && a.AdminTokenFile != "" {
		b, err := os.ReadFile(a.AdminTokenFile)
		if err != nil {
			return "", false, fmt.Errorf("auth.admin_token_file: %w", err)
		}
		token = strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
		if token == "" {
			return "", false, fmt.Errorf("auth.admin_token_file %s is empty", a.AdminTokenFile)
		}
	}
	if env := os.Getenv("MESH_ADMIN_TOKEN"); env != "" {
		token = env
	}
	switch a.AdminScope {
	case "", "all":
	case "writes":
		writesOnly = true
	default:
		return "", false, fmt.Errorf("auth.admin_scope %q: want all or writes", a.AdminScope)
	}
	return token, writesOnly, nil
}
