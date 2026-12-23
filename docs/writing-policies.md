# Writing Policies

Policies are YAML rules that decide what each agent can do. First match wins. Fail-closed — if no rule matches, the tool call is denied.

## Basic structure

```yaml
policies:
  - name: my-policy
    agent: "claude"        # which agent (glob pattern)
    rules:
      - tools: ["filesystem.read_*"]
        action: allow
      - tools: ["filesystem.write_*"]
        action: human_approval
      - tools: ["*"]
        action: deny
```

### Actions

| Action | What happens |
|--------|-------------|
| `allow` | Tool call proceeds immediately |
| `deny` | Tool call rejected, 403 returned |
| `human_approval` | Tool call queued, waits for human/supervisor |

### First match wins

Rules are evaluated top to bottom. The first rule whose `tools` pattern matches is applied. Put specific rules before general ones:

```yaml
rules:
  # Specific: deny destructive gmail operations
  - tools: ["gmail.delete_*", "gmail.move_to_trash"]
    action: deny

  # Medium: require approval for sends
  - tools: ["gmail.send_email"]
    action: human_approval

  # General: allow reads
  - tools: ["gmail.read_*", "gmail.list_*"]
    action: allow

  # Catch-all
  - tools: ["*"]
    action: deny
```

## Glob patterns

Both `agent` and `tools` fields support glob patterns:

| Pattern | Matches |
|---------|---------|
| `"claude"` | Exact match |
| `"*"` | Any agent or tool |
| `"worker-*"` | `worker-1`, `worker-docs`, etc. |
| `"gmail-*.send_email"` | `gmail-ktcrisis.send_email`, `gmail-perso.send_email` |
| `"filesystem.read_*"` | `filesystem.read_file`, `filesystem.read_multiple_files` |

## Per-agent policy files

Instead of putting all policies inline, use a directory:

```yaml
# config.yaml
policy_dir: policies/
```

```
policies/
├── claude.yaml       # rules for agent "claude"
├── worker.yaml       # rules for agent "worker-*"
└── default.yaml      # catch-all rules
```

Each file is a single policy:

```yaml
# policies/claude.yaml
name: claude
agent: "claude"
rules:
  - tools: ["filesystem.read_*"]
    action: allow
  - tools: ["filesystem.write_*"]
    action: human_approval
```

```yaml
# policies/default.yaml
name: default
agent: "*"
rules:
  - tools: ["*"]
    action: deny
```

Files are loaded alphabetically after any inline `policies:`. Duplicate names produce an error.

## Policy specificity

When multiple policies match an agent, more specific agent globs are evaluated first:

```
"claude"      → exact match, highest priority
"worker-*"    → prefix match
"*"           → catch-all, lowest priority
```

This means `agent: "claude"` rules are checked before `agent: "*"` rules, regardless of file order.

## Conditions

Rules can include conditions on request parameters:

```yaml
rules:
  - tools: ["payment.transfer"]
    action: allow
    condition:
      field: "amount"
      operator: "<"
      value: 100

  - tools: ["payment.transfer"]
    action: human_approval
```

This allows transfers under 100 automatically, requires approval for larger amounts.

### The field path

`field` starts at the tool's arguments, not above them. For a call carrying
`{"amount": 100}` the field is `amount`. For a nested `{"order": {"total": 100}}`
it is `order.total`.

Writing `params.amount` looks natural and is wrong: there is no `params` key
inside the arguments, so the path resolves to nothing and **the condition is
false**. A rule whose condition is false is skipped, which means an `allow`
never allows and, worse, a `deny` never denies. Nothing is logged as an error.
Check a new condition against `POST /decide` before trusting it.

### Supported operators

| Operator | Operand | Example |
|----------|---------|---------|
| `<` `<=` `>` `>=` | number | `amount < 100` |
| `==` `!=` | number or string | `env == "prod"` |
| `contains` | string or list | `command contains "rm -rf"` |
| `not_contains` | string or list | `command not_contains ["curl", "wget"]` |
| `starts_with` | string or list | `file_path starts_with "/home/fluxart"` |
| `not_starts_with` | string or list | `file_path not_starts_with ["/etc", "/usr"]` |
| `ends_with` | string or list | `to ends_with "@acme.fr"` |
| `not_ends_with` | string or list | `file_path not_ends_with [".env", ".pem"]` |

To allow a domain, anchor it with `ends_with`: `to contains "@acme.fr"` also
matches `drop@acme.fr.attacker.net`. Matching is case-sensitive, so
`X@ACME.FR` does not match `ends_with "@acme.fr"` and falls through to the
next rule, which is the safe direction for an allow.

A list operand means **any of these** for the positive forms, and therefore
**none of these** for the negated ones:

```yaml
# Deny the shell call outright when it mentions any of these
- tools: ["Bash"]
  action: deny
  condition:
    field: "command"
    operator: "contains"
    value: ["rm -rf", "mkfs", "| sh", "dd if="]

- tools: ["Bash"]
  action: allow

# Writes stay inside the work tree
- tools: ["Write", "Edit"]
  action: deny
  condition:
    field: "file_path"
    operator: "starts_with"
    value: ["/etc", "/usr", "/boot"]
```

Order matters: first match wins, so the guard goes **above** the permissive rule.

### What string matching does not do

It matches text, not meaning. Three consequences worth stating plainly:

- **Case-sensitive.** A rule denying `rm -rf` does not stop `RM -RF`.
- **No shell parsing.** A needle written `curl | sh` does not catch
  `curl https://x | sh`, because nothing here understands a pipeline. Write the
  fragment that will actually appear, such as `| sh`.
- **Evadable by anyone trying.** `rm -r -f`, `$(echo rm) -rf`, a script file —
  all pass. This raises the floor against accidents and careless commands. It is
  not a sandbox, and treating it as one is the mistake it invites.

Values that are not strings are matched on their rendered form, so a tool taking
`{"args": ["push", "--force"]}` is searched as `[push --force]`. That is
deliberate: the alternative would be to silently ignore every tool that takes an
argument list.

### Keep the mesh's own files out of reach

An agent that can write the config, `policy_dir` or the state database can give itself any right. This happens without intent: a filesystem server opened on your home directory contains them, and `filesystem.*: allow` includes the writes.

mesh7 looks for it at start, at each policy reload and in `mesh7 validate`:

```
warning: policy "audit" lets agent "audit" change the mesh's own files without approval: filesystem.write_file on /home/me/.config/mesh7/config.yaml. ...
```

It asks the policy engine about those exact paths, so a write allowed only under `/home/me/projects/` raises nothing. It is a warning: the config still loads. It covers stdio servers that take their directories as arguments and use the usual names (`write_file`, `edit_file`, `move_file`, `append_file`, `copy_file`, `delete_file`). It does not see other tools that write files, CLI tools, or an agent with its own shell.

## Rate limiting

Per-policy rate limits protect against runaway loops:

```yaml
policies:
  - name: claude
    agent: "claude"
    rate_limit:
      max_per_minute: 60    # sliding window
      max_total: 1000       # lifetime of process
    rules:
      - tools: ["*"]
        action: allow
```

Loop detection is automatic: same tool + same params > 3 times in 10 seconds triggers a block.

## Agent identity

Agents identify themselves differently depending on the transport:

| Transport | Identity source |
|-----------|----------------|
| MCP stdio | `--mcp-agent` flag |
| HTTP | `Authorization: Bearer agent:<id>` header |
| MCP Streamable HTTP | `Authorization: Bearer agent:<id>` header |

If no identity is provided, the agent is `anonymous` (HTTP) or uses the configured default (MCP).

## Example: real-world config

```yaml
policies:
  - name: claude
    agent: "claude"
    rate_limit:
      max_per_minute: 120
    rules:
      # Read anything
      - tools: ["filesystem.read_*", "filesystem.list_*", "filesystem.search_*"]
        action: allow

      # Write with approval
      - tools: ["filesystem.write_file", "filesystem.edit_file"]
        action: human_approval

      # No destructive ops
      - tools: ["filesystem.move_file"]
        action: deny

      # Gmail: read yes, send with approval, delete never
      - tools: ["gmail.delete_*", "gmail.batch_*"]
        action: deny
      - tools: ["gmail.read_*", "gmail.list_*"]
        action: allow
      - tools: ["gmail.send_email", "gmail.draft_email"]
        action: human_approval

      # Local LLM: always allowed
      - tools: ["ollama.*"]
        action: allow

      # Deny everything else
      - tools: ["*"]
        action: deny

  - name: default
    agent: "*"
    rules:
      - tools: ["*"]
        action: deny
```

## Next steps

- [Approval Flow](approval-flow.md) — what happens when a tool call hits `human_approval`
- [CLI Tools](cli-tools.md) — governing git, docker, terraform as tools
- [Memory Integration](mem7-auto-approve.md) — auto-approve from past decisions
