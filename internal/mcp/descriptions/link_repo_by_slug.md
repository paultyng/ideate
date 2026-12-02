Link a repository to the idea identified by `slug` (orchestrator
equivalent of `link_repo`, which is session-scoped).

A worktree is created at `<idea>/repos/<name>/`, branched off the per-idea
default branch unless `branch` is supplied. The auto-derived leaf name is
based on the repo's origin URL; pass `name` to override on collisions.

Used by the unarchive workflow — `unarchive_idea` returns the repo
URLs that were released on archive; the orchestrator re-links them via
this tool without needing to spawn an idea session.

Refuses on archived ideas (status gating in Phase 1).

Trust: Claude Code prompts about trusting a repo's whole worktree family unless `projects[<repo root>].hasTrustDialogAccepted` is true in `~/.claude.json`. If the repo is untrusted the tool links nothing and returns an error starting `repo_untrusted: <root>`. Ask the user, in one message naming the root, whether to link and trust that whole repository. Call again with `trust_repo: true` only after an explicit yes; never pass it pre-emptively and never answer for the user. The result is JSON: `{name, trusted, trust_changed, trust_error?}`.
