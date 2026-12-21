# Agent Instructions

`AGENTS.md` is the canonical engineering, testing, release, and issue-tracking guide for `a2acli`.

## Coding Standards & UI Invariants

- **Project Structure**: Go CLI entry points live in `cmd/a2acli/` (e.g., `main.go`, `chat.go`, `auth.go`, `help.go`, `style.go`). Shared packages live under `internal/`.
- **Build System & Quality Gates**: Use the `Makefile` (`build`, `run`, `lint`, `test-e2e`, `conformance-report`, `install`, `clean`). `make lint` (`golangci-lint`) and `go test -race ./cmd/... ./internal/...` MUST pass before concluding any code task.
- **Code Formatting & Linter Guardrails**:
  - Rely exclusively on `go fmt ./...` (do not assume `goimports` is installed).
  - Always use the blank identifier `_` for unused parameters in Cobra command handlers (`revive`).
  - Keep command handlers and e2e tests below `gocyclo` 30 by extracting transport, flag, and test helpers early.
  - Avoid deprecated Go 1.26+ stdlib crypto fields (`SA1019`: use `pub.Bytes()` and `ecdsa.ParseUncompressedPublicKey` instead of `ecdsa.PublicKey.X`/`.Y`).
  - If `golangci-lint` fails due to a config `version` mismatch, do not downgrade project lint rules.
- **Charm v2 & Non-TTY Styling**:
  - Use `charm.land/{bubbletea,bubbles,lipgloss}/v2` for TUIs and terminal styling (do not re-introduce deprecated `github.com/charmbracelet/*` v1 direct dependencies).
  - Adhere to `docs/CLI_DESIGN_BEST_PRACTICES.md` (Tufte-inspired, high data-ink ratio) and the Ayu semantic tokens in `cmd/a2acli/style.go`.
  - **Never call raw `lipgloss.Style.Render()` for stdout** — `lipgloss/v2` emits ANSI escape codes even on non-TTY pipes. Always render through `ttyStyle` (`StyleAccent`, `StyleCommand`, `StyleMuted`, `StylePass`, `StyleWarn`, `StyleFail`, `StyleID`, `StyleArtifact`), which automatically degrades to plain text when `!isTTY()`, `NO_COLOR != ""`, or `-o text`.
  - Keep user-facing human commands (`discover`, `send`, `chat`, `conformance`, `--help`) styled with `Style*` tokens and verify visual parity with and without `NO_COLOR=1`.
- **A2A Protocol Alignment & Self-Documentation**:
  - Command groups mirror A2A concepts: **Discovery & Identity**, **Messaging & Tasks**, **Server & Conformance**, and **Client Configuration**.
  - Every Cobra command MUST include `Long` and `Example` fields and preserve `rootCmd.SetHelpFunc(colorizedHelpFunc)`.
  - Use `fatalf(format, err, hint)` / `fatalCode(...)` to surface actionable hints for common failure states (missing auth, `EXTENSION_SUPPORT_REQUIRED`, `SignInRequiredError`, unreachable servers).
  - Support dynamic transport negotiation (`gRPC > JSON-RPC > HTTP+JSON`), preferring gRPC when advertised on the `AgentCard`.
- **XDG Cache & Config Isolation**:
  - Support `.env` and XDG Base Directory paths (`~/.config/a2acli/config.yaml`, `~/.config/a2acli/oauth-grants/` with `0600` perms, `~/.cache/a2acli/cards/`).
  - **Never call `os.UserCacheDir()` directly** — macOS ignores `XDG_CACHE_HOME`. Always route cache paths through `getCacheDir()` in `cmd/a2acli/cache.go`.

## Protocol Versioning & SDK Invariants

- **Strict v2 Imports**: Always import `github.com/a2aproject/a2a-go/v2/...` with the `/v2` suffix.
- **Protobuf Registration Conflicts**: Keep `GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore` set (via env or `init()`) whenever both v0.3 and v1.0 A2A SDK types are linked.
- **ServiceParams Case Normalization**: `a2aclient.ServiceParams.Append(key, ...)` lowercases header/param keys internally; always read back via `ServiceParams.Get(key)`.
- **Canonical Extension Header**: Always use `a2a.SvcParamExtensions` (`A2A-Extensions`), never legacy `X-A2A-Extensions`.
- **Cross-Repo Fixture Alignment**:
  - `make test-e2e` and `make conformance-report` depend on `a2a-go` (override via `A2A_GO_SRC`, e.g., clone the matching `v2.x` release tag from `go.mod` into `/tmp/a2a-go` if `../../github/a2a-go` is absent) and `a2a-simple` (`ghchinoy/a2a-experiments`, override via `A2A_SIMPLE_SRC`).
  - Keep `a2a-go/v2` and Go toolchain versions aligned with `a2a-simple`, and pin external repo checkouts in `.github/workflows/*.yml` using **full 40-character commit SHAs** (`actions/checkout@v4` fails on 7-char short SHAs).

## Testing & QA

- **Offline In-Process E2E First**: Prefer deterministic in-process `httptest` + `a2asrv` + `a2a-go/v2/a2aclient/oauth/oauthtest` suites in `e2e/` (see `e2e/v240_test.go`, `e2e/v250_test.go`) when adding protocol, auth, or REPL features so CI validates wire behavior offline without external servers.
- **Test Environment Isolation**: Every e2e test invoking the compiled binary MUST isolate both `XDG_CACHE_HOME` and `XDG_CONFIG_HOME` with `t.TempDir()` and set `GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore`.
- **Conformance Suite (`make test-e2e`)**: Always run `make test-e2e` (and `make conformance-report VERSION=vX.Y.Z A2A_GO_SRC=... A2A_SIMPLE_SRC=...` before releases). TCK SUTs should be compiled to temp binaries (never `go run`) and waited on during teardown so ports `9999`/`9998` never leak.
- **Non-Interactive Modes**: Every new command/output MUST bypass Bubble Tea gracefully under `--output json`, `--output text`, `--no-tui`, `A2ACLI_NO_TUI=true`, or piped stdin/stdout.
- **Standard Go Tests Only**: Avoid `bats-core` or external shell test frameworks; use Go's `testing` package + `os/exec`.

## Releasing & Documentation Gates

- **GoReleaser via GitHub Actions**: Never manually publish binary artifacts or edit `version.go`.
- **Pre-Release Checklist**:
  1. Update `CHANGELOG.md` (Keep a Changelog v1.1.0) and regenerate `docs/CONFORMANCE_REPORT.md` via `make conformance-report VERSION=vX.Y.Z A2A_GO_SRC=... A2A_SIMPLE_SRC=...`.
  2. Update (or file `bd` tasks for) all four documentation surfaces when user-facing commands/flags change: `README.md`, `docs/MANUAL.md`, `docs-site/` (Astro Starlight), and `skills/a2acli/` (Agent Skills plugin).
  3. Commit and push `main`, then **pause for human review / local smoke testing** before creating and pushing a `vX.Y.Z` tag.
  4. After tagging and pushing `vX.Y.Z`, monitor both `Release` and `Conformance CI` workflows to completion and verify GitHub Release, Homebrew (`ghchinoy/homebrew-tap`), and winget (`microsoft/winget-pkgs`).
- **Release Secrets Note**: `WINGET_GITHUB_TOKEN` MUST be a **classic** GitHub PAT with `public_repo` scope (fine-grained PATs fail to open fork PRs against `microsoft/winget-pkgs`). See `docs/RELEASING.md`.

## Issue Tracking

This project uses **bd (beads)** in Dolt mode for issue tracking (writes auto-commit to Dolt; do not run legacy `bd sync` or manually `git add .beads/`). Run `bd` write commands sequentially to avoid Dolt lock contention.
Run `bd prime` for workflow context, or install hooks (`bd hooks install`) for auto-injection.

**Quick reference:**
- `bd ready` - Find unblocked work
- `bd create "Title" --type task --priority 2` - Create issue
- `bd close <id>` - Complete work
- `bd dolt push` - Push beads to remote

For full workflow details: `bd prime`

<!-- BEGIN BEADS INTEGRATION -->
## Issue Tracking with bd (beads)

**IMPORTANT**: This project uses **bd (beads)** for ALL issue tracking. Do NOT use markdown TODOs, task lists, or other tracking methods.

### Why bd?

- Dependency-aware: Track blockers and relationships between issues
- Git-friendly: Dolt-powered version control with native sync
- Agent-optimized: JSON output, ready work detection, discovered-from links
- Prevents duplicate tracking systems and confusion

### Quick Start

**Check for ready work:**

```bash
bd ready --json
```

**Create new issues:**

```bash
bd create "Issue title" --description="Detailed context" -t bug|feature|task -p 0-4 --json
bd create "Issue title" --description="What this issue is about" -p 1 --deps discovered-from:bd-123 --json
```

**Claim and update:**

```bash
bd update <id> --claim --json
bd update bd-42 --priority 1 --json
```

**Complete work:**

```bash
bd close bd-42 --reason "Completed" --json
```

### Issue Types

- `bug` - Something broken
- `feature` - New functionality
- `task` - Work item (tests, docs, refactoring)
- `epic` - Large feature with subtasks
- `chore` - Maintenance (dependencies, tooling)

### Priorities

- `0` - Critical (security, data loss, broken builds)
- `1` - High (major features, important bugs)
- `2` - Medium (default, nice-to-have)
- `3` - Low (polish, optimization)
- `4` - Backlog (future ideas)

### Workflow for AI Agents

1. **Check ready work**: `bd ready` shows unblocked issues
2. **Claim your task atomically**: `bd update <id> --claim`
3. **Work on it**: Implement, test, document
4. **Discover new work?** Create linked issue:
   - `bd create "Found bug" --description="Details about what was found" -p 1 --deps discovered-from:<parent-id>`
5. **Complete**: `bd close <id> --reason "Done"`

### Auto-Sync

bd automatically syncs via Dolt:

- Each write auto-commits to Dolt history
- Use `bd dolt push`/`bd dolt pull` for remote sync
- No manual export/import needed!

### Important Rules

- ✅ Use bd for ALL task tracking
- ✅ Always use `--json` flag for programmatic use
- ✅ Link discovered work with `discovered-from` dependencies
- ✅ Check `bd ready` before asking "what should I work on?"
- ❌ Do NOT create markdown TODO lists
- ❌ Do NOT use external issue trackers
- ❌ Do NOT duplicate tracking systems

For more details, see README.md and docs/QUICKSTART.md.

## Landing the Plane (Session Completion)

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds. This mirrors the `bd prime` SESSION CLOSE PROTOCOL — run `bd prime` for the authoritative, up-to-date version.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create bd issues for anything that needs follow-up (link with `--deps discovered-from:<parent-id>` when relevant).
2. **Run quality gates** (if code changed) - Tests, linters, builds. Optionally run `bd preflight` for pre-PR checks.
3. **Update issue status** - Close finished work (`bd close <id1> <id2> ...`), update in-progress items. Beads auto-commit to Dolt.
4. **COMMIT AND PUSH** - This is MANDATORY. Follow the git checklist:
   ```bash
   git status                 # 1. check what changed
   git add <files>            # 2. stage code changes
   git commit -m "..."        # 3. commit code
   git pull --rebase          # 4. integrate remote changes before pushing
   git push                   # 5. push to remote
   git status                 # MUST show "up to date with origin"
   ```
   Beads issue changes auto-commit to Dolt and travel with your git push. If you maintain a separate Dolt remote, also run `bd dolt push`.
5. **Clean up** - Clear stashes, prune remote branches.
6. **Verify** - All code committed AND pushed; `git status` clean.
7. **Hand off** - Provide context for the next session; capture durable insights with `bd remember "..."`.

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds.
- NEVER skip the git status → add → commit → push checklist.
- NEVER stop before pushing - that leaves work stranded locally.
- NEVER say "ready to push when you are" - YOU must push.
- If push fails, resolve and retry until it succeeds.

<!-- END BEADS INTEGRATION -->


<!-- headroom:rtk-instructions -->
# RTK (Rust Token Killer) - Token-Optimized Commands

When running shell commands, **always prefix with `rtk`**. This reduces context
usage by 60-90% with zero behavior change. If rtk has no filter for a command,
it passes through unchanged — so it is always safe to use.

## Key Commands
```bash
# Git (59-80% savings)
rtk git status          rtk git diff            rtk git log

# Files & Search (60-75% savings)
rtk ls <path>           rtk read <file>         rtk grep <pattern>
rtk find <pattern>      rtk diff <file>

# Test (90-99% savings) — shows failures only
rtk pytest tests/       rtk cargo test          rtk test <cmd>

# Build & Lint (80-90% savings) — shows errors only
rtk tsc                 rtk lint                rtk cargo build
rtk prettier --check    rtk mypy                rtk ruff check

# Analysis (70-90% savings)
rtk err <cmd>           rtk log <file>          rtk json <file>
rtk summary <cmd>       rtk deps                rtk env

# GitHub (26-87% savings)
rtk gh pr view <n>      rtk gh run list         rtk gh issue list

# Infrastructure (85% savings)
rtk docker ps           rtk kubectl get         rtk docker logs <c>

# Package managers (70-90% savings)
rtk pip list            rtk pnpm install        rtk npm run <script>
```

## Rules
- In command chains, prefix each segment: `rtk git add . && rtk git commit -m "msg"`
- For debugging, use raw command without rtk prefix
- `rtk proxy <cmd>` runs command without filtering but tracks usage
<!-- /headroom:rtk-instructions -->
