package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KTCrisis/flux7-mesh/config"
)

func TestSelfWriteWarnings(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, "conf")
	work := filepath.Join(home, "work")
	link := filepath.Join(home, "link")
	for _, d := range []string{filepath.Join(conf, "policies"), work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(conf, link); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(conf, "config.yaml")

	rule := func(action string, c *config.Condition, tools ...string) config.Rule {
		return config.Rule{Tools: tools, Action: action, Condition: c}
	}
	inWork := &config.Condition{Field: "path", Operator: "starts_with", Value: config.Text(work + "/")}
	inHome := &config.Condition{Field: "path", Operator: "starts_with", Value: config.Text(home + "/")}

	for name, c := range map[string]struct {
		args  []string
		rules []config.Rule
		want  bool
	}{
		"glob allow over the config":      {[]string{"-y", "fs", home}, []config.Rule{rule("allow", nil, "fs.*")}, true},
		"root given as a flag":            {[]string{"--root=" + home}, []config.Rule{rule("allow", nil, "fs.*")}, true},
		"root reached through a link":     {[]string{link}, []config.Rule{rule("allow", nil, "fs.edit_file")}, true},
		"condition that covers the files": {[]string{home}, []config.Rule{rule("allow", inHome, "fs.write_file")}, true},
		"condition that leaves them out":  {[]string{home}, []config.Rule{rule("allow", inWork, "fs.write_file")}, false},
		"root elsewhere":                  {[]string{work}, []config.Rule{rule("allow", nil, "fs.*")}, false},
		"reads only":                      {[]string{home}, []config.Rule{rule("allow", nil, "fs.read_*")}, false},
		"a human is asked":                {[]string{home}, []config.Rule{rule("human_approval", nil, "fs.*")}, false},
		"denied first":                    {[]string{home}, []config.Rule{rule("deny", nil, "fs.*_file"), rule("allow", nil, "fs.*")}, false},
	} {
		cfg := &config.Config{
			PolicyDir:   "policies",
			StoragePath: filepath.Join(conf, "state.db"),
			MCPServers:  []config.MCPServerConfig{{Name: "fs", Transport: "stdio", Command: "npx", Args: c.args}},
		}
		got := selfWriteWarnings(cfg, []config.Policy{{Name: "p", Agent: "a", Rules: c.rules}}, cfgPath)
		if (len(got) > 0) != c.want {
			t.Errorf("%s: warnings %q, want some: %v", name, got, c.want)
		}
		if c.want && len(got) > 0 {
			for _, f := range []string{cfgPath, filepath.Join(conf, "policies"), cfg.StoragePath} {
				if !strings.Contains(got[0], f) {
					t.Errorf("%s: %s not named in %q", name, f, got[0])
				}
			}
		}
	}
}

// The config is legal, so validate says ok; the warning goes to stderr.
func TestValidateWarnsAboutSelfWrite(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	body := "mcp_servers:\n  - {name: fs, transport: stdio, command: npx, args: [" + dir + "]}\n" +
		"policies:\n  - {name: p, agent: a, rules: [{tools: [\"fs.*\"], action: allow}]}\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	if code := runValidate([]string{cfg}, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	if !strings.Contains(errw.String(), "warning: policy \"p\"") || strings.Contains(out.String(), "warning") {
		t.Errorf("stdout %q\nstderr %q", out.String(), errw.String())
	}
}
