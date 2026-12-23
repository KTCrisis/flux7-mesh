# Warn when a policy lets an agent rewrite the mesh's own files

- **Problem**: `upstreams.md` said that the real boundary is where the config, `policy_dir` and the state database live, but nothing checked it. On a workstation the filesystem server was opened on the home directory, which holds all three, and one policy allowed `filesystem.*`: that agent could rewrite every policy, applied at once by hot reload (found 2026-12-23, during an external review).
- **Decision**: `mesh7 validate`, the start and each policy reload name the policies that allow such a write without approval. It is a warning, not a refusal: the config is legal, and refusing it at start would take down every tool of a working installation.
- **Why ask the engine**: warning as soon as a root contains the files would never stop on such a workstation, and would be ignored. The check evaluates each write tool on the exact paths, conditions included, and goes quiet once the rule is fixed.
- **Limit**: it knows the write tools of the reference filesystem server by name, for stdio servers whose directories are arguments. Other tools that write, CLI tools and an agent's own shell are not seen: silence is not a proof.
- **Where**: `cmd/mesh7/selfwrite.go`, called by `validate.go` and `mesh.go`; `docs/writing-policies.md`.
