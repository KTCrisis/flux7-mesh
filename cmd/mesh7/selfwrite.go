package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/KTCrisis/flux7-mesh/config"
	"github.com/KTCrisis/flux7-mesh/policy"
)

// fileWriters are the tools of the reference filesystem MCP server, and of its
// common variants, that can replace the content of a file.
var fileWriters = []string{"write_file", "edit_file", "move_file", "append_file", "copy_file", "delete_file"}

// selfWriteWarnings names every policy that lets an agent rewrite, through the
// mesh and with no human asked, the files the mesh is governed by: its config,
// its policies, its state database. Such an agent can give itself any right.
//
// It puts the question to the policy engine for each of those files, so a rule
// with a condition on the path is judged on the path. It sees stdio servers
// that take their directories as arguments and use the tool names above;
// silence is not a proof for the others.
func selfWriteWarnings(cfg *config.Config, policies []config.Policy, configPath string) []string {
	engine := policy.NewEngine(policies)
	files := governanceFiles(cfg, configPath)

	var out []string
	for _, s := range cfg.MCPServers {
		if s.Command == "" {
			continue
		}
		var exposed []string
		for _, f := range files {
			if coveredBy(s.Args, f) {
				exposed = append(exposed, f)
			}
		}
		for _, p := range policies {
			var tools, targets []string
			for _, w := range fileWriters {
				tool := s.Name + "." + w
				hit := false
				for _, f := range exposed {
					// the path arguments of the tools above
					args := map[string]any{"path": f, "source": f, "destination": f}
					// Rule: a more specific policy may decide for this agent
					if d := engine.Evaluate(p.Agent, tool, args); d.Action == "allow" && d.Rule == p.Name {
						hit = true
						targets = appendNew(targets, f)
					}
				}
				if hit {
					tools = append(tools, tool)
				}
			}
			if len(tools) > 0 {
				out = append(out, fmt.Sprintf(
					"policy %q lets agent %q change the mesh's own files without approval: %s on %s. Deny these tools or ask for approval, or keep these files outside the directories of server %q",
					p.Name, p.Agent, strings.Join(tools, ", "), strings.Join(targets, ", "), s.Name))
			}
		}
	}
	return out
}

func logSelfWrite(cfg *config.Config, policies []config.Policy, configPath string) {
	for _, w := range selfWriteWarnings(cfg, policies, configPath) {
		slog.Warn(w)
	}
}

// governanceFiles are the paths whose content decides what the mesh allows.
// For policy_dir it is a file that may not exist yet: adding one is enough.
func governanceFiles(cfg *config.Config, configPath string) []string {
	var files []string
	add := func(p string) {
		if abs, err := filepath.Abs(p); err == nil {
			files = append(files, abs)
		}
	}
	if configPath != "" {
		add(configPath)
	}
	if dir := cfg.PolicyDir; dir != "" {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(filepath.Dir(configPath), dir)
		}
		add(filepath.Join(dir, "any.yaml"))
	}
	if cfg.StoragePath != "" {
		add(cfg.StoragePath)
	}
	return files
}

// coveredBy reports whether one of a server's arguments is a directory that
// contains file, links followed on both sides.
func coveredBy(args []string, file string) bool {
	file = filepath.Join(realPath(filepath.Dir(file)), filepath.Base(file))
	for _, a := range args {
		if _, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "-") {
			a = v // --root=/srv
		}
		if info, err := os.Stat(a); err != nil || !info.IsDir() {
			continue
		}
		rel, err := filepath.Rel(realPath(a), file)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func appendNew(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}
