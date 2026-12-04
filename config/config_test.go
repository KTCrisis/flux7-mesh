package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBasic(t *testing.T) {
	yaml := `
port: 8080
policies:
  - name: test
    agent: "*"
    rules:
      - tools: ["*"]
        action: allow
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != 8080 {
		t.Errorf("port = %d, want 8080", cfg.Port)
	}
	if len(cfg.Policies) != 1 {
		t.Errorf("policies = %d, want 1", len(cfg.Policies))
	}
}

func TestLoadDefaultPort(t *testing.T) {
	yaml := `
policies:
  - name: default
    agent: "*"
    rules:
      - tools: ["*"]
        action: deny
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != 9090 {
		t.Errorf("port = %d, want 9090 (default)", cfg.Port)
	}
}

func TestLoadMCPServers(t *testing.T) {
	yaml := `
port: 9090
mcp_servers:
  - name: filesystem
    transport: stdio
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "/tmp"]
    env:
      FOO: bar
  - name: remote
    transport: sse
    url: "http://localhost:8080/sse"
    headers:
      Authorization: "Bearer token"
policies: []
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.MCPServers) != 2 {
		t.Fatalf("mcp_servers = %d, want 2", len(cfg.MCPServers))
	}

	fs := cfg.MCPServers[0]
	if fs.Name != "filesystem" {
		t.Errorf("name = %q, want filesystem", fs.Name)
	}
	if fs.Transport != "stdio" {
		t.Errorf("transport = %q, want stdio", fs.Transport)
	}
	if fs.Command != "npx" {
		t.Errorf("command = %q, want npx", fs.Command)
	}
	if len(fs.Args) != 3 {
		t.Errorf("args = %d, want 3", len(fs.Args))
	}
	if fs.Env["FOO"] != "bar" {
		t.Errorf("env[FOO] = %q, want bar", fs.Env["FOO"])
	}

	remote := cfg.MCPServers[1]
	if remote.Transport != "sse" {
		t.Errorf("transport = %q, want sse", remote.Transport)
	}
	if remote.URL != "http://localhost:8080/sse" {
		t.Errorf("url = %q", remote.URL)
	}
	if remote.Headers["Authorization"] != "Bearer token" {
		t.Errorf("headers[Authorization] = %q", remote.Headers["Authorization"])
	}
}

func TestLoadConditions(t *testing.T) {
	yaml := `
port: 9090
policies:
  - name: limited
    agent: "support-*"
    rules:
      - tools: ["create_refund"]
        action: allow
        condition:
          field: "amount"
          operator: "<"
          value: 500
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rule := cfg.Policies[0].Rules[0]
	if rule.Condition == nil {
		t.Fatal("condition is nil")
	}
	if rule.Condition.Field != "amount" {
		t.Errorf("field = %q", rule.Condition.Field)
	}
	if rule.Condition.Operator != "<" {
		t.Errorf("operator = %q", rule.Condition.Operator)
	}
	if !rule.Condition.Value.IsNum || rule.Condition.Value.Num != 500 {
		t.Errorf("value = %+v", rule.Condition.Value)
	}
}

func TestLoadApprovalConfig(t *testing.T) {
	yaml := `
port: 9090
approval:
  timeout_seconds: 120
policies: []
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Approval.TimeoutSeconds != 120 {
		t.Errorf("timeout_seconds = %d, want 120", cfg.Approval.TimeoutSeconds)
	}
}

func TestLoadApprovalDefault(t *testing.T) {
	yaml := `
policies: []
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Approval.TimeoutSeconds != 300 {
		t.Errorf("timeout_seconds = %d, want 300 (default)", cfg.Approval.TimeoutSeconds)
	}
}

func TestLoadCLITools(t *testing.T) {
	yaml := `
policies: []
cli_tools:
  - name: terraform
    bin: terraform
    default_action: human_approval
    commands:
      plan:
        timeout: 120s
      apply:
        allowed_args: ["-target"]
        timeout: 300s
  - name: kubectl
    bin: kubectl
    strict: true
    commands:
      get:
        allowed_args: ["-n", "--namespace"]
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CLITools) != 2 {
		t.Fatalf("cli_tools = %d, want 2", len(cfg.CLITools))
	}
	tf := cfg.CLITools[0]
	if tf.Name != "terraform" {
		t.Errorf("name = %q, want terraform", tf.Name)
	}
	if tf.DefaultAction != "human_approval" {
		t.Errorf("default_action = %q", tf.DefaultAction)
	}
	if len(tf.Commands) != 2 {
		t.Errorf("commands = %d, want 2", len(tf.Commands))
	}
	if tf.Commands["apply"].Timeout != "300s" {
		t.Errorf("apply timeout = %q", tf.Commands["apply"].Timeout)
	}
}

func TestLoadCLIToolsValidation(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"missing name", `
policies: []
cli_tools:
  - bin: terraform
`, true},
		{"missing bin", `
policies: []
cli_tools:
  - name: terraform
`, true},
		{"duplicate name", `
policies: []
cli_tools:
  - name: tf
    bin: terraform
  - name: tf
    bin: terraform
`, true},
		{"invalid default_action", `
policies: []
cli_tools:
  - name: terraform
    bin: terraform
    default_action: maybe
`, true},
		{"strict without commands", `
policies: []
cli_tools:
  - name: kubectl
    bin: kubectl
    strict: true
`, true},
		{"invalid timeout", `
policies: []
cli_tools:
  - name: terraform
    bin: terraform
    commands:
      plan:
        timeout: notaduration
`, true},
		{"valid simple mode", `
policies: []
cli_tools:
  - name: gh
    bin: gh
    default_action: allow
`, false},
		{"valid bare mode", `
policies: []
cli_tools:
  - name: play7
    bin: /home/user/bin/play7.exe
    default_action: allow
    bare:
      allowed_args: ["--port", "--out"]
      timeout: 2m
`, false},
		{"bare with commands", `
policies: []
cli_tools:
  - name: play7
    bin: play7
    bare: {}
    commands:
      list: {}
`, true},
		{"bare with strict", `
policies: []
cli_tools:
  - name: play7
    bin: play7
    strict: true
    bare: {}
`, true},
		{"bare invalid timeout", `
policies: []
cli_tools:
  - name: play7
    bin: play7
    bare:
      timeout: notaduration
`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := writeTempFile(t, tt.yaml)
			_, err := Load(f)
			if (err != nil) != tt.wantErr {
				t.Errorf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestLoadFileNotFound(t *testing.T) {
	_, err := Load("/nonexistent/path.yaml")
	if err == nil {
		t.Error("expected error for missing file")
	}
}

// --- policy_dir tests ---

func TestPolicyDir_Basic(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "scout7.yaml"), []byte(`
name: scout7
agent: "scout7"
rules:
  - tools: ["searxng.*"]
    action: allow
  - tools: ["*"]
    action: deny
`), 0o644)

	os.WriteFile(filepath.Join(policyDir, "default.yaml"), []byte(`
name: default
agent: "*"
rules:
  - tools: ["*"]
    action: deny
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`
port: 9090
policy_dir: ./policies
`), 0o644)

	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Policies) != 2 {
		t.Fatalf("policies = %d, want 2", len(cfg.Policies))
	}
	// os.ReadDir sorts by name: default before scout7
	if cfg.Policies[0].Name != "default" {
		t.Errorf("first policy = %q, want default", cfg.Policies[0].Name)
	}
	if cfg.Policies[1].Name != "scout7" {
		t.Errorf("second policy = %q, want scout7", cfg.Policies[1].Name)
	}
}

func TestPolicyDir_MergeWithInline(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "scout7.yaml"), []byte(`
name: scout7
agent: "scout7"
rules:
  - tools: ["*"]
    action: deny
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`
policy_dir: ./policies
policies:
  - name: claude
    agent: "claude"
    rules:
      - tools: ["*"]
        action: allow
`), 0o644)

	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Policies) != 2 {
		t.Fatalf("policies = %d, want 2", len(cfg.Policies))
	}
	// Inline first, then dir
	if cfg.Policies[0].Name != "claude" {
		t.Errorf("first = %q, want claude (inline)", cfg.Policies[0].Name)
	}
	if cfg.Policies[1].Name != "scout7" {
		t.Errorf("second = %q, want scout7 (dir)", cfg.Policies[1].Name)
	}
}

func TestPolicyDir_DuplicateName(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "scout7.yaml"), []byte(`
name: scout7
agent: "scout7"
rules:
  - tools: ["*"]
    action: deny
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`
policy_dir: ./policies
policies:
  - name: scout7
    agent: "scout7"
    rules:
      - tools: ["*"]
        action: allow
`), 0o644)

	_, err := Load(cfgFile)
	if err == nil {
		t.Fatal("expected error for duplicate policy name")
	}
}

func TestPolicyDir_DuplicateInDir(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "01-foo.yaml"), []byte(`
name: foo
agent: "foo"
rules:
  - tools: ["*"]
    action: deny
`), 0o644)

	os.WriteFile(filepath.Join(policyDir, "02-foo.yaml"), []byte(`
name: foo
agent: "foo"
rules:
  - tools: ["*"]
    action: allow
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`policy_dir: ./policies`), 0o644)

	_, err := Load(cfgFile)
	if err == nil {
		t.Fatal("expected error for duplicate policy name in dir")
	}
}

func TestPolicyDir_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`
policy_dir: ./policies
policies:
  - name: inline
    agent: "*"
    rules:
      - tools: ["*"]
        action: deny
`), 0o644)

	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Policies) != 1 {
		t.Fatalf("policies = %d, want 1", len(cfg.Policies))
	}
}

func TestPolicyDir_MissingDir(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`policy_dir: ./nonexistent`), 0o644)

	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v (expected warning, not error)", err)
	}
	if len(cfg.Policies) != 0 {
		t.Errorf("policies = %d, want 0", len(cfg.Policies))
	}
}

func TestPolicyDir_NotSet(t *testing.T) {
	yaml := `
policies:
  - name: test
    agent: "*"
    rules:
      - tools: ["*"]
        action: allow
`
	f := writeTempFile(t, yaml)
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Policies) != 1 {
		t.Errorf("policies = %d, want 1", len(cfg.Policies))
	}
}

func TestPolicyDir_MissingName(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "bad.yaml"), []byte(`
agent: "test"
rules:
  - tools: ["*"]
    action: deny
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`policy_dir: ./policies`), 0o644)

	_, err := Load(cfgFile)
	if err == nil {
		t.Fatal("expected error for missing name in policy file")
	}
}

func TestPolicyDir_RateLimit(t *testing.T) {
	dir := t.TempDir()
	policyDir := filepath.Join(dir, "policies")
	os.Mkdir(policyDir, 0o755)

	os.WriteFile(filepath.Join(policyDir, "scout7.yaml"), []byte(`
name: scout7
agent: "scout7"
rate_limit:
  max_per_minute: 30
  max_total: 1000
rules:
  - tools: ["*"]
    action: allow
`), 0o644)

	cfgFile := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgFile, []byte(`policy_dir: ./policies`), 0o644)

	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Policies[0].RateLimit == nil {
		t.Fatal("rate_limit is nil")
	}
	if cfg.Policies[0].RateLimit.MaxPerMinute != 30 {
		t.Errorf("max_per_minute = %d, want 30", cfg.Policies[0].RateLimit.MaxPerMinute)
	}
}

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(content)
	f.Close()
	return f.Name()
}

func TestTLSConfigEnabled(t *testing.T) {
	if (TLSConfig{}).Enabled() {
		t.Error("empty TLS config should be disabled")
	}
	if (TLSConfig{CertFile: "c.pem"}).Enabled() {
		t.Error("cert without key should be disabled")
	}
	if (TLSConfig{KeyFile: "k.pem"}).Enabled() {
		t.Error("key without cert should be disabled")
	}
	if !(TLSConfig{CertFile: "c.pem", KeyFile: "k.pem"}).Enabled() {
		t.Error("both cert and key should be enabled")
	}
}

func TestLoadApprovalChannel(t *testing.T) {
	for _, channel := range []string{"queue", "tty", "tty-fallback"} {
		yaml := "approval:\n  channel: " + channel + "\npolicies: []\n"
		f := writeTempFile(t, yaml)
		cfg, err := Load(f)
		if err != nil {
			t.Fatalf("Load(channel=%s): %v", channel, err)
		}
		if cfg.Approval.Channel != channel {
			t.Errorf("channel = %q, want %q", cfg.Approval.Channel, channel)
		}
	}
}

func TestLoadApprovalChannelDefault(t *testing.T) {
	f := writeTempFile(t, "policies: []\n")
	cfg, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Approval.Channel != "tty-fallback" {
		t.Errorf("channel = %q, want tty-fallback (default)", cfg.Approval.Channel)
	}
}

func TestLoadApprovalChannelInvalid(t *testing.T) {
	f := writeTempFile(t, "approval:\n  channel: webhook\npolicies: []\n")
	if _, err := Load(f); err == nil {
		t.Fatal("expected error for unknown approval.channel")
	}
}

// A policy's name and its file name are different things: claude.local.yaml
// declares `name: claude`. Anything that wants to edit the file needs to be
// told which one it is rather than guessing from the name.
func TestPolicyDirRecordsSourceFile(t *testing.T) {
	dir := t.TempDir()
	polDir := filepath.Join(dir, "policies")
	if err := os.MkdirAll(polDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(polDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("claude.local.yaml", "name: claude\nagent: claude\nrules:\n  - tools: [\"*\"]\n    action: allow\n")
	write("default.yaml", "name: default\nagent: \"*\"\nrules:\n  - tools: [\"*\"]\n    action: deny\n")

	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("port: 9090\npolicy_dir: ./policies\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"claude": "claude.local.yaml", "default": "default.yaml"}
	seen := 0
	for _, p := range cfg.Policies {
		if w, ok := want[p.Name]; ok {
			seen++
			if p.SourceFile != w {
				t.Errorf("policy %q source_file = %q, want %q", p.Name, p.SourceFile, w)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("loaded %d of %d policies", seen, len(want))
	}
}

// SourceFile is set by the loader, never by YAML: a policy must not be able to
// claim it came from a file it did not.
func TestPolicyCannotDeclareItsOwnSourceFile(t *testing.T) {
	dir := t.TempDir()
	polDir := filepath.Join(dir, "policies")
	os.MkdirAll(polDir, 0o755)
	os.WriteFile(filepath.Join(polDir, "real.yaml"),
		[]byte("name: x\nagent: x\nsource_file: ../../etc/passwd\nrules: []\n"), 0o644)

	cfgPath := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgPath, []byte("port: 9090\npolicy_dir: ./policies\n"), 0o644)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cfg.Policies {
		if p.Name == "x" && p.SourceFile != "real.yaml" {
			t.Errorf("source_file = %q, want real.yaml — YAML must not set it", p.SourceFile)
		}
	}
}

func TestLoadRejectsUnknownPolicyAction(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("policy_dir: policies\n"), 0o644)
	os.Mkdir(filepath.Join(dir, "policies"), 0o755)
	file := filepath.Join(dir, "policies", "claude.yaml")
	write := func(action string) {
		os.WriteFile(file, []byte("name: claude\nagent: claude\nrules:\n  - tools: [\"gmail.*\"]\n    action: allow\n  - tools: [\"*\"]\n    action: "+action+"\n"), 0o644)
	}

	write("human_approval")
	if _, err := Load(cfg); err != nil {
		t.Fatalf("valid actions refused: %v", err)
	}
	if _, _, err := LoadPolicies(cfg); err != nil {
		t.Fatalf("valid actions refused by LoadPolicies: %v", err)
	}

	for _, action := range []string{"human_aproval", "approve", "Allow", `""`} {
		write(action)
		_, err := Load(cfg)
		if err == nil || !strings.Contains(err.Error(), "unknown action") || !strings.Contains(err.Error(), "claude.yaml") || !strings.Contains(err.Error(), "rule 2") {
			t.Errorf("Load with action %s: err = %v, want an unknown-action error naming claude.yaml rule 2", action, err)
		}
		if _, _, err := LoadPolicies(cfg); err == nil {
			t.Errorf("LoadPolicies accepted action %s", action)
		}
	}
}

func TestListenAddrFollowsHost(t *testing.T) {
	cases := []struct {
		host       string
		addr       string
		local      string
		everywhere bool
	}{
		{"", ":9090", "http://localhost:9090", true},
		{"127.0.0.1", "127.0.0.1:9090", "http://localhost:9090", false},
		{"localhost", "localhost:9090", "http://localhost:9090", false},
		{"::1", "[::1]:9090", "http://localhost:9090", false},
		{"0.0.0.0", "0.0.0.0:9090", "http://localhost:9090", false},
		{"192.168.1.20", "192.168.1.20:9090", "http://192.168.1.20:9090", false},
	}
	for _, c := range cases {
		yaml := "port: 9090\n"
		if c.host != "" {
			yaml += "host: \"" + c.host + "\"\n"
		}
		cfg, err := Load(writeTempFile(t, yaml))
		if err != nil {
			t.Fatalf("host %q: Load: %v", c.host, err)
		}
		if got := cfg.ListenAddr(); got != c.addr {
			t.Errorf("host %q: ListenAddr = %q, want %q", c.host, got, c.addr)
		}
		if got := cfg.LocalURL(); got != c.local {
			t.Errorf("host %q: LocalURL = %q, want %q", c.host, got, c.local)
		}
		if got := cfg.ListensEverywhere(); got != c.everywhere {
			t.Errorf("host %q: ListensEverywhere = %v, want %v", c.host, got, c.everywhere)
		}
	}
}

func TestHostMustBeAnAddress(t *testing.T) {
	for _, host := range []string{"my-laptop.lan", "127.0.0.1:9090", "http://localhost"} {
		if _, err := Load(writeTempFile(t, "port: 9090\nhost: \""+host+"\"\n")); err == nil {
			t.Errorf("host %q: Load accepted it, want an error", host)
		}
	}
}
