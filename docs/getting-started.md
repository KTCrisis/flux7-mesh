# Getting Started

Install mesh7, write your first policy, and make a governed tool call. Five minutes.

## Install

=== "Go install"

    ```bash
    go install github.com/KTCrisis/flux7-mesh/cmd/mesh7@latest
    ```

=== "Binary (Linux amd64)"

    ```bash
    curl -L $(curl -s https://api.github.com/repos/KTCrisis/mesh7/releases/latest \
      | grep browser_download_url | grep linux_amd64 | cut -d '"' -f 4) \
      -o mesh7 && chmod +x mesh7 && sudo mv mesh7 /usr/local/bin/
    ```

Verify:

```bash
mesh7 --version
```

## Minimal config

Create `config.yaml`:

```yaml
host: 127.0.0.1   # only this machine can reach the mesh; without it, every interface

mcp_servers:
  - name: filesystem
    transport: stdio
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "/home/user"]

policies:
  - name: default
    agent: "*"
    rules:
      - tools: ["filesystem.read_file", "filesystem.list_directory"]
        action: allow
      - tools: ["filesystem.write_file"]
        action: human_approval
      - tools: ["*"]
        action: deny
```

This config:

1. Connects to the filesystem MCP server
2. Allows read operations
3. Requires human approval for writes
4. Denies everything else

## Run with Claude Code

```bash
claude mcp add --scope user mesh7 -- mesh7 --mcp --config "$PWD/config.yaml" --mcp-agent claude
```

`--scope user` makes the mesh available in every project; the path is absolute because Claude Code does not always start in this folder. Claude Code now reaches the filesystem server through mesh7. Its built-in tools (`Bash`, `Write`...) need the [harness hook](harness-hook.md). Open Claude Code and try:

```
> Read the file config.yaml
```

This should work (policy: allow). Now try:

```
> Write "hello" to /home/user/test.txt
```

You'll see an approval prompt. Say yes — mesh7 traces the decision.

## Run with Antigravity CLI

```bash
agy mcp add mesh7 -- mesh7 --mcp --config "$PWD/config.yaml" --mcp-agent antigravity
```

This needs a mesh7 later than v0.24.0: up to that version, Antigravity drops every tool. `--mcp-agent` is the name policies and traces know the client by. Its default is `claude`: without the flag, Antigravity would get Claude's policy. Its own shell and file tools do not go through the mesh.

## Tool names

An MCP client sees `filesystem_read_file`; policies, traces and approvals say `filesystem.read_file`. Always write policies with the dot.

## Run standalone (HTTP mode)

```bash
mesh7 --config config.yaml
```

```bash
# List available tools
curl http://localhost:9090/tools | python3 -m json.tool

# Call a tool
curl -X POST http://localhost:9090/tool/filesystem.read_file \
  -H "Authorization: Bearer agent:my-script" \
  -H "Content-Type: application/json" \
  -d '{"params":{"path":"/home/user/config.yaml"}}'

# Check traces
curl http://localhost:9090/traces | python3 -m json.tool
```

## What just happened

```
Your agent ──► mesh7 ──► filesystem MCP server
                  │
                  ├── policy check (allow / deny / human_approval)
                  ├── rate limit check
                  ├── trace recorded (JSONL)
                  └── approval queue (if human_approval)
```

Every tool call is logged. Every policy decision is traceable. The agent doesn't know the proxy exists.

## Next steps

- [Writing Policies](writing-policies.md) — per-agent rules, globs, conditions
- [Approval Flow](approval-flow.md) — approval queue, grants, CLI
- [Deployment Modes](deployment-modes.md) — solo dev, team, Managed Agents
