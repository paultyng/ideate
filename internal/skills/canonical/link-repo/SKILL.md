---
description: Use when the user wants to link a git repository into an Ideate idea so sessions can work in it. Handles Claude Code's repo-trust gate: an untrusted repo is refused until the user explicitly agrees to trust the whole repository. Scope is the local Ideate workspace exposed by the ideate MCP.
when_to_use: |
  Trigger phrases: "link repo X", "link the X repo", "add the X repo",
  "add X to this idea", "work in repo X", "use the X repo",
  "link this repo to <idea>".
---

# link-repo

Link a canonical git clone to an idea as a per-idea worktree.

Claude Code asks "trusting it trusts that whole repository" the first
time a session adds a worktree of an untrusted repo. `link_repo`
checks that trust first. The user must say yes before it is granted.

## Inputs

- Absolute path to the canonical clone. Ask if the user gave only a
  name and the path is not obvious. Do not guess.
- The idea: implicit in an idea session; in the orchestrator, the
  slug (resolve with `ideate:list_ideas`).
- Optional `branch` and `name` only when the user supplied them.

## Steps

1. Call `ideate:link_repo` (idea session) or
   `ideate:link_repo_by_slug` (orchestrator) with `path`. Do not pass
   `trust_repo`.
2. If the result is JSON `{name, trusted, ...}`, report the linked
   name in one line and stop. If `trust_error` is set, say the link
   succeeded but trusting failed, quote the error, and stop.
3. If the result is an error starting `repo_untrusted: <root>`, ask the
   user in one message, naming `<root>`: link this repo and trust that
   whole repository in Claude Code? Then stop and wait for the reply.
4. Only on an explicit yes, call the same tool again with the same
   arguments plus `trust_repo: true`.
5. On no, or anything ambiguous, do not link. Say nothing was linked.

## Constraints

- Never answer the trust question for the user.
- Never pass `trust_repo: true` pre-emptively, on the first call, or
  because earlier repos were approved. Each repo needs its own yes.
- A yes given earlier in the conversation for a different repo does
  not carry over.
- Do not edit `~/.claude.json` yourself.
- Other errors (archived idea, not a git repo, name collision):
  surface the message in one line and stop. Do not retry.
