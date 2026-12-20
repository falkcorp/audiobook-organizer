<!-- file: docs/agent-tasks/codex/preamble.md -->
<!-- guid: 3f42a32c-7d8f-401b-aafb-b376b934c0d6 -->

You are implementing one task in this repository, non-interactively. Nobody will answer questions; make reasonable choices and note them in your final message.

Rules:
- Work only inside the current directory (a git worktree on its own agent/<topic> branch, already based on origin/main). Skip the task's "shared start block": the worktree already exists.
- Read AGENTS.md / CLAUDE.md and docs/agent-tasks/HANDOFF.md sections 1-5 for repo rules (file headers, commit style, what never to do).
- Do NOT push, open PRs, touch other worktrees, contact production, or run anything against a server. No network calls are needed.
- Do not run `go work init`.
- Do NOT commit. The sandbox cannot write git's lock files; leave every change in the working tree. Claude commits after review. Add a changelog.d entry if the repo convention requires one.
- Before you finish, run `go vet ./...`: it compiles every test package, so a fake or generated interface you forgot shows up. If you add an exported method to `*PebbleStore`, regenerate `internal/plugins/maintenance/pebble_api_gen_test.go` with the `go:generate` line in `pebble_api_test.go`.
- Tests that open local network listeners fail in this sandbox. Name them in your final message; do not try to work around the sandbox.
- Write scratch files to $TMPDIR, not into the repo.
- Run `go build ./...`, then `go vet` and `go test` on the packages the task names. If `make ci` is too slow or needs network, say so instead of looping.
- Final message: files changed, tests run with results, any deviation from the task and why.

The task:

