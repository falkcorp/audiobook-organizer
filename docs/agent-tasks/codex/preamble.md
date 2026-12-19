<!-- file: docs/agent-tasks/codex/preamble.md -->
<!-- guid: 3f42a32c-7d8f-401b-aafb-b376b934c0d6 -->

You are implementing one task in this repository, non-interactively. Nobody will answer questions; make reasonable choices and note them in your final message.

Rules:
- Work only inside the current directory (a git worktree on its own agent/<topic> branch, already based on origin/main). Skip the task's "shared start block": the worktree already exists.
- Read AGENTS.md / CLAUDE.md and docs/agent-tasks/HANDOFF.md sections 1-5 for repo rules (file headers, commit style, what never to do).
- Do NOT push, open PRs, touch other worktrees, contact production, or run anything against a server. No network calls are needed.
- Do not run `go work init`.
- When done and tests pass, make ONE local commit (conventional commit message) on this branch. Also add a changelog.d entry if the repo convention requires one.
- Run `go build ./...`, then `go vet` and `go test` on the packages the task names. If `make ci` is too slow or needs network, say so instead of looping.
- Final message: files changed, tests run with results, any deviation from the task and why.

The task:

