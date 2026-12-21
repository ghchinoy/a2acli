# a2acli Reference Manual

The complete command and flag reference for `a2acli`. For a gentle introduction,
start with the [README's 5-minute tutorial](../README.md). This document is the
manual you reach for once you know your way around.

## Contents

- [Command Grammar](#command-grammar)
- [Output Modes](#output-modes)
- [Discovery & Identity](#discovery--identity)
- [Messaging & Tasks](#messaging--tasks)
- [Server & Mocking](#server--mocking)
- [Authentication](#authentication)
- [Conformance](#conformance)
- [Client Configuration](#client-configuration)
- [Global Flags](#global-flags)
- [Shell Completion](#shell-completion)
- [Agent & Automation](#agent--automation)

## Command Grammar

```
a2acli <verb> [noun] [positional-args] [flags]
```

**Verbs** map directly to A2A Protocol RPCs. **Nouns** are used where a verb spans
multiple resource types (`list tasks`). **Positional args** are required IDs or
message text. **Flags** are optional modifiers.

| Pattern | Example | Notes |
|---|---|---|
| `verb` | `a2acli discover` | Verb only — single resource type |
| `verb message` | `a2acli send "Hello"` | Positional message text |
| `verb id` | `a2acli get <taskID>` | Positional task ID |
| `verb noun` | `a2acli list tasks` | Noun disambiguates resource |

The agent URL is always a flag (`--service-url / -u`) rather than a positional
argument. This enables named environment profiles in config — you rarely need to
type a URL at all once configured.

**Noun-verb aliases.** For parity with the A2A official CLI's noun-verb grammar,
each task/card verb is also reachable under a `card` or `task` parent command.
These are additive aliases — they share the exact flags, output, and exit codes
of the flat verb — so either grammar works:

| Noun-verb path | Flat verb |
|---|---|
| `a2acli card get` | `a2acli discover` |
| `a2acli task get <taskID>` | `a2acli get <taskID>` |
| `a2acli task cancel <taskID>` | `a2acli cancel <taskID>` |
| `a2acli task list` | `a2acli list tasks` |
| `a2acli task subscribe <taskID>` | `a2acli subscribe <taskID>` |
| `a2acli task push-config ...` | `a2acli push-config ...` |

## Output Modes

Output modes are controlled by `--output`:

| Mode | Flag | Use when |
|---|---|---|
| `tui` | default | Interactive terminal with Charm v2 streaming UI and Ayu light/dark semantic styling |
| `text` | `--output text` | Non-interactive, ANSI-free human-readable output (CI logs, piped output) |
| `compact` | `--output compact` | Concise single-block task and artifact summary |
| `json` | `--output json` | Machine-readable (scripts, agents). Single JSON document by default; JSONL when `--stream` is passed |
| `jsonl` | `--output jsonl` | Alias of `json`, accepted for scripting parity with the A2A spec's `text\|json\|jsonl` vocabulary; behaves identically to `json` |

`-n` / `--no-tui` is a backwards-compatible shorthand for `--output json`.

In `--output json` mode, the result is a **single JSON document** unless
`--stream` is given, in which case each event is emitted as its own line
(JSONL). The `--stream` switch is caller-controlled and is never inferred from
configuration, an environment variable, or terminal detection (SPEC §11.3).

**Error envelope.** On failure in `--output json` mode, `a2acli` emits the A2A
CLI spec error envelope (SPEC §11.4 / Appendix B) as the structured payload on
**stdout**; human diagnostics stay on `stderr`:
```json
{
  "error": {
    "code": "A2ACLI_ERR_AUTH_FAILED",
    "message": "SendMessage failed: unexpected HTTP status: 401 Unauthorized",
    "hint": "Stored token for https://agent.example.com is expired. Run: a2acli auth login -u https://agent.example.com",
    "a2aCode": 401
  }
}
```
CLI-local failures use the `A2ACLI_ERR_*` namespace (SPEC Appendix D):
`A2ACLI_ERR_USAGE`, `A2ACLI_ERR_CARD_NOT_FOUND`, `A2ACLI_ERR_CARD_INVALID`,
`A2ACLI_ERR_UNREACHABLE`, `A2ACLI_ERR_CREDENTIALS_MISSING`,
`A2ACLI_ERR_AUTH_FAILED`, `A2ACLI_ERR_TIMEOUT`, and `A2ACLI_ERR_INTERNAL`.
Usage errors (unknown command/flag, bad flag combination) exit with code `2`;
other failures exit `1`; success exits `0` (SPEC §11.6).

When stdout is not a terminal, `a2acli` automatically degrades from `tui` to
`text`, so streaming works correctly in pipes, CI, and agent contexts without any
flags. It also degrades on `CI=true` and `NO_COLOR`.

## Discovery & Identity

### `discover` — Inspect an Agent

Fetch and display an agent's `AgentCard`, registered skills, advertised tenants,
JWS signature metadata (`alg`, `kid`), and security requirements. Accepts an
optional positional `[url]` or `--service-url`/`-u`.

AgentCards are cached on disk (`$XDG_CACHE_HOME/a2acli/cards/`) alongside their
HTTP `ETag`. When a cached entry expires, `a2acli` revalidates it with
`If-None-Match` (`304 Not Modified`) before re-downloading the full payload.
Pass `--no-cache` to bypass the cache.

```bash
a2acli discover http://localhost:9001

# Fetch the richer, authenticated extended card (requires auth)
a2acli discover --service-url https://agent.example.com --extended

# Verify RFC 7515 JWS + RFC 8785 JCS AgentCard signatures
a2acli discover https://agent.example.com --verify-signature --jwks-url https://keys.example.com/.well-known/jwks.json
a2acli discover https://agent.example.com --verify-signature --public-key ./agent-pub.pem
```

| Flag | Description |
|---|---|
| `--extended` | Fetch the authenticated extended AgentCard via `GetExtendedAgentCard` (requires a token; the agent must advertise `extendedAgentCard: true`) |
| `--verify-signature` | Cryptographically verify JWS/JCS signatures on the AgentCard via `a2a-go/v2/a2acrypto` (fails with `A2ACLI_ERR_CARD_INVALID` on tampering or untrusted keys) |
| `--jwks-url` | Trusted JWKS URL allowlist for `--verify-signature` (repeatable) |
| `--public-key` | Path to a trusted PEM, JWK, or JWKS public key file for `--verify-signature` |

## Messaging & Tasks

### `send` — Send a Message

Send a message to initiate or continue a task. *(Maps to the A2A Protocol's
`SendMessage` RPC.)*

```bash
a2acli send "Generate a project plan" --out-dir ./output/
```

By default, `send` **blocks** until the task reaches a terminal or interrupted
state and returns a single result document. Pass `--stream` to follow live
updates instead (JSONL in `-o json` mode; SPEC §11.3). When stdin is not a
terminal, the message is read from stdin:

```bash
echo "Summarize Q3 results" | a2acli send --skill summarize --output json
cat prompt.txt | a2acli send
a2acli send "Generate a project plan" --stream        # follow live updates
```

> **Deprecation:** `--wait` / `--sync` were used to opt out of the old
> stream-by-default behavior. Blocking is now the default, so these flags are
> hidden, deprecated no-ops retained only for backwards compatibility.

| Flag | Short | Description |
|---|---|---|
| `--skill` | `-s` | Target a specific skill on the agent |
| `--stream` | — | Follow live updates as a JSONL event stream (opt-in; SPEC §11.3). Default blocks and emits a single document |
| `--immediate` / `--async` | — | Fire-and-forget: submit the task and return its ID immediately without waiting or streaming (`--async` is the canonical spec spelling) |
| `--wait` / `--sync` | `-w` | Deprecated no-op (hidden) — blocking is now the default |
| `--full` | — | Show complete artifact content without truncation (default: 500 char preview) |
| `--out-dir` | `-d` | Save artifacts to a directory |
| `--file` | `-f` | Save artifact to a specific filename |
| `--instruction-file` | `-i` | Path to a file with supplemental instructions |
| `--attach` | — | Attach a local file as a message part (repeatable; MIME type auto-detected) |
| `--data` | — | Attach a JSON value as a `DataPart` (repeatable) |
| `--parts` | — | Message parts as a raw JSON array |
| `--json` | — | Complete A2A `Message` as a JSON object (overrides text arg and other input flags) |
| `--accept` | — | Accepted output MIME types (`SendMessageConfig.AcceptedOutputModes`; repeatable or comma-separated) |
| `--structured-input` | — | JSON response (or `@file`) answering a pending `a2aext/structuredinput` schema on an `input-required` task (auto-activates the extension via `A2A-Extensions`) |
| `--input-id` | — | Request ID for `--structured-input` (auto-detected from `--task` when omitted) |

When an agent pauses a task in `TASK_STATE_INPUT_REQUIRED` with a pending
`a2aext/structuredinput` schema, `a2acli` renders the required JSON Schema fields
and any validation errors automatically. Reply with:

```bash
a2acli send --task <task_id> --structured-input '{"email":"ada@example.com"}'
```

### `chat` (`repl`) — Interactive Multi-Turn Chat

Start a multi-turn conversation loop against an A2A agent. In an interactive
terminal, `chat` launches a Bubble Tea v2 REPL (`charm.land/bubbletea/v2`); in
non-TTY pipes or with `-o text` / `-o json`, it degrades to a line-oriented
stdin/stdout REPL (emitting one JSON response object per turn in `-o json` mode).

`chat` preserves `contextID` across turns automatically and retains the active
`taskID` whenever the agent responds with `TASK_STATE_INPUT_REQUIRED` or
`TASK_STATE_AUTH_REQUIRED`, clearing it once the task reaches a terminal state.

```bash
# Interactive Bubble Tea v2 REPL
a2acli chat http://127.0.0.1:9001
a2acli repl https://agent.example.com --skill chat

# Scripted multi-turn conversation over stdin (JSON output)
printf "hello\nfollow up\n/new\nfresh thread\n/exit\n" | a2acli chat http://127.0.0.1:9001 -o json
```

| Flag | Short | Description |
|---|---|---|
| `--skill` | `-s` | Target a specific skill ID on every turn |

**REPL slash commands:** `/help` (list commands), `/card` (inspect discovered AgentCard), `/context` (show current `contextID` and active `taskID`), `/new` or `/clear` (reset conversation thread), `/exit` or `/quit` (end session).

### `subscribe` (`watch`) — Subscribe to a Task

Subscribe to an active task's event stream. *(Maps to the A2A Protocol's
`SubscribeToTask` RPC.)*

```bash
a2acli subscribe <task_id> --out-dir ./output/
```

| Flag | Short | Description |
|---|---|---|
| `--out-dir` | `-d` | Save artifacts to a directory as they arrive |
| `--file` | `-f` | Save artifact to a specific filename |

### `get` — Get Task Status

Retrieve the state and artifacts of a specific task. *(Maps to the A2A Protocol's
`GetTask` RPC.)*

```bash
a2acli get <task_id> --out-dir ./output/
a2acli get <task_id> --wait                 # poll until terminal/interrupted
a2acli get <task_id> --history 20 -o json   # include recent conversation history
```

| Flag | Short | Description |
|---|---|---|
| `--out-dir` | `-d` | Save artifacts to a directory |
| `--file` | `-f` | Save artifact to a specific filename |
| `--full` | — | Show complete artifact content without truncation |
| `--wait` | — | Poll until the task reaches a terminal or interrupted (`input-required`/`auth-required`) state (SPEC §9.3). Without it, `get` returns the current state once |
| `--poll-interval` | — | Interval between polls while `--wait` is set (default `2s`, per SPEC §9.3); the overall budget is `--timeout` (a deadline surfaces as `A2ACLI_ERR_TIMEOUT`) |
| `--history` | — | Include up to *n* task history messages (maps to the A2A `historyLength` request field, SPEC §10.3) |

### `list` — List Tasks

Query an agent for historical tasks. *(Maps to the A2A Protocol's `ListTasks` RPC.
The server must support history.)*

```bash
a2acli list tasks --limit 10
a2acli list tasks --status completed
a2acli list tasks --context ctx-123
```

| Flag | Default | Description |
|---|---|---|
| `--limit` | `10` | Maximum number of tasks to return |
| `--page-token` | — | Pagination token for the next page |
| `--context` | — | Filter by context ID |
| `--status` | — | Filter by task state (`submitted`, `working`, `completed`, `failed`, `canceled`, `rejected`) |

### `cancel` — Cancel a Task

Cancel an active task. *(Maps to the A2A Protocol's `CancelTask` RPC.)*

```bash
a2acli cancel <task_id>
a2acli cancel <task_id> --metadata reason=user_aborted --metadata '{"source":"cli"}'
```

| Flag | Description |
|---|---|
| `--metadata` | Attach metadata to `CancelTaskRequest.Metadata` (`key=value` or JSON object; repeatable) |

### `push-config` — Push Notification Configs

Register, list, retrieve, and delete push-notification callbacks for a task.
*(Maps to the A2A Protocol's `CreateTaskPushNotificationConfig` and related RPCs.)*

```bash
a2acli push-config create <task_id> https://myserver.example.com/notify
a2acli push-config create <task_id> https://cb.example.com/notify \
  --auth-scheme Bearer --auth-credentials mytoken --id my-config
a2acli push-config list <task_id>
a2acli push-config get <task_id> <config_id>
a2acli push-config delete <task_id> <config_id>
```

### `download` — Download Artifacts

Download artifacts produced by a task to a local directory.

```bash
a2acli download <task_id> --out-dir ./downloads
```

| Flag | Short | Description |
|---|---|---|
| `--out-dir` | `-d` | Directory to save artifacts to |
| `--file` | `-f` | Save artifact to a specific filename |
| `--full` | — | Show complete artifact content without truncation |

## Server & Mocking

### `serve` — Run a Mock Agent

Spin up an A2A-compliant echo agent locally for testing and development.

```bash
a2acli serve --echo --port 9001
```

| Flag | Default | Description |
|---|---|---|
| `--port` | `9001` | Listen port |
| `--host` | `127.0.0.1` | Bind address |
| `--echo` | — | Return the user's message as the response |

## Authentication

The `auth` command obtains, inspects, and revokes OAuth 2.1 grants via
`a2a-go/v2/a2aclient/oauth.Manager`. It discovers Authorization Servers from the
AgentCard or RFC 9728 Protected Resource Metadata
(`/.well-known/oauth-protected-resource`), stores grants under
`$XDG_CONFIG_HOME/a2acli/oauth-grants/` (`0600` permissions), and attaches and
refreshes Bearer tokens automatically via `oauth.Manager.Plugin()` — no `--token`
flag needed once logged in. Legacy AgentCards declaring inline-only endpoints
fall back to the Mithlond CIMD loopback PKCE flow (`~/.config/a2acli/tokens/`).

```bash
# Browser-based OAuth 2.1 Authorization Code + PKCE (uses an ephemeral loopback port)
a2acli auth login --service-url https://agent.example.com

# Headless / SSH terminals: RFC 8628 Device Authorization Grant
a2acli auth login --device --service-url https://agent.example.com
a2acli auth login --device --issuer https://idp.example.com --scope "openid profile"

# Or log in using a named environment
a2acli auth login --env mithlond

# Check stored grant validity
a2acli auth status --service-url https://agent.example.com

# Print the raw access token (useful for scripts that need the token explicitly)
TOKEN=$(a2acli auth token --service-url https://agent.example.com)

# Remove the stored grant
a2acli auth logout --service-url https://agent.example.com
```

| `auth login` Flag | Description |
|---|---|
| `--device` | Use OAuth 2.0 Device Authorization Grant (RFC 8628) — prints a verification URL and user code for headless/SSH terminals |
| `--issuer` | Override the OAuth Authorization Server issuer URL |
| `--scope` | Requested OAuth scopes (repeatable or comma-separated) |
| `--client-id` | Override the default CIMD client ID (`https://ghchinoy.github.io/a2acli/metadata.json`) |

After `auth login`, all commands (`send`, `chat`, `discover`, `conformance`,
etc.) attach and refresh tokens automatically. When a protected server returns a
`401` OAuth challenge and no grant is stored, `a2acli` surfaces an actionable
`a2acli auth login` hint.

> **Note for non-interactive contexts (CI, agents):** Use `--device` for headless
> human approval, `auth token` to export an existing token for scripting, or
> pass a token directly via `--token` / `--bearer` (`A2ACLI_BEARER`).

## Conformance

### `conformance` — A2A Conformance Smoke Check

Run a quick sequence of checks against a live A2A server: AgentCard well-formed,
optional JWS/JCS signature verification, auth gating (auto-uses stored grant if
available), and a round-trip send. Non-zero exit code on failure.

```bash
a2acli conformance --service-url http://localhost:9001
a2acli conformance --env mithlond --output json   # uses stored token automatically
a2acli conformance https://agent.example.com --verify-signature --jwks-url https://keys.example.com/.well-known/jwks.json
```

### `a2ui validate` — A2UI Extension Conformance

Validate that a server emits a conformant **A2UI v1.0** extension stream — at the
wire level, against the official A2UI JSON Schemas, with no UI renderer required.
Activates the A2UI extension via the canonical `A2A-Extensions` header.

```bash
a2acli a2ui validate --service-url http://localhost:9002
a2acli a2ui validate -u http://localhost:9002 --output json
```

## Client Configuration

```bash
a2acli config                   # Show active environment and config file location
a2acli config show              # Show every effective setting with its resolved source
a2acli config env list          # List configured environments and token status
a2acli config env add <name> --service-url <url> [--transport <grpc|jsonrpc|rest>] [--tenant <id>]
                                # Add or update a named environment profile
a2acli config env use <name>    # Set the default environment
a2acli config env remove <name> # Delete an environment profile
a2acli version                  # Print version information
```

`config show` prints each setting's effective **value** and the **source** it
resolved from — `flag`, `env`, `config-file`, or `default` (SPEC §8.3 /
CONFIG_002), following the precedence below. It is read-only. Credential values
(`token`, `bearer`, `api-key`) are **always redacted** (`<redacted>`), regardless
of `--output` or `--verbose` (SPEC §12.1). Add `--output json` for a
machine-readable array.

```console
$ a2acli config show
Config File Used: /home/me/.config/a2acli/config.yaml
Active Environment: prod

SETTING      VALUE                 SOURCE
service-url  https://agent.corp    config-file
protocol     1.0.0                 default
transport    grpc                  flag
token        <redacted>            config-file
bearer       (unset)               default
api-key      (unset)               default
```

`a2acli` supports named environments via an XDG Base Directory compliant config
file at `~/.config/a2acli/config.yaml`. This lets you switch between local,
staging, and production agents without repeating URLs and tokens.

```yaml
# ~/.config/a2acli/config.yaml
default_env: "local"

envs:
  local:
    service_url: "http://127.0.0.1:9001"

  staging:
    service_url: "https://staging-agent.internal.corp"
    token: "my-staging-auth-token"         # static token; or omit and use auth login

  mithlond:
    service_url: "https://candir.mithlond.com"
    # token omitted — stored automatically by 'a2acli auth login --env mithlond'
    # transport omitted — auto-selected from AgentCard (JSONRPC in this case)
```

Use the `--env` (`-e`) flag to select an environment:

```bash
a2acli auth login --env mithlond           # one-time browser login
a2acli send "name star silver quenya" --env mithlond --skill name-generate
a2acli conformance --env mithlond          # auth gating auto-resolved from grant store
```

Supported fields per environment: `service_url`, `token` (static, takes precedence
over grant/token store), `transport` (pin a specific transport, e.g. `jsonrpc`),
and `tenant` (A2A v1.0.1 multi-tenancy identifier; overrides `AgentInterface.Tenant`).

Precedence: **CLI Flags > Environment Variables > Config File > Defaults.**

Environment variables follow the pattern `A2ACLI_<FLAG>` (e.g.
`A2ACLI_SERVICE_URL`, `A2ACLI_TENANT`).

## Global Flags

| Flag | Description |
|---|---|
| `-u, --service-url` | Base URL of the A2A service (default: `http://127.0.0.1:9001`) |
| `-a, --agent-card`, `--endpoint` | Aliases of `--service-url`; env `A2ACLI_AGENT_CARD` / `A2ACLI_ENDPOINT` |
| `--tenant` | A2A v1.0.1 tenant identifier (`A2ACLI_TENANT` or `envs.<env>.tenant`); overrides any `AgentInterface.Tenant` advertised on the AgentCard |
| `--extension` | Activate an A2A protocol extension URI via the canonical `A2A-Extensions` header (repeatable or comma-separated) |
| `-t, --token` | Authorization token (if omitted, stored grant from `auth login` is used automatically) |
| `--bearer` | Bearer token credential (`Authorization: Bearer …`); env `A2ACLI_BEARER`. Wins over `--token` |
| `--api-key` | API-key credential, attached per the card's declared scheme (default header `X-Api-Key`); env `A2ACLI_API_KEY` |
| `--auth` | Authorization headers, e.g. `Bearer …` (repeatable) |
| `--svc-param` | Service parameters, e.g. `key=value` (repeatable) |
| `-k, --task`, `--task-id` | Existing Task ID to continue (for active tasks) |
| `--context`, `--context-id` | Context ID for multi-turn conversation thread |
| `-r, --ref` | Task ID to reference for cross-task artifact chaining (does not continue conversation) |
| `--strict` | Fail fast on warnings (e.g. continuing terminal tasks) |
| `-n, --no-tui` | Output JSON/NDJSON instead of the interactive TUI (alias for `-o json`) |
| `-o, --output` | Output mode: `tui` (default), `text` (plain/CI), `compact`, `json` (single JSON doc or JSONL with `--stream`), `jsonl` (alias of `json`) |
| `--no-cache` | Bypass AgentCard disk cache and fetch fresh |
| `-v, --verbose` | Print diagnostic info to stderr (transport, token resolution, events) |
| `-p, --protocol`, `--a2a-version` | A2A protocol version: `1.0.0` or `0.3.0` (default: `1.0.0`) |
| `--transport` | Preferred transport: `grpc`, `jsonrpc`, or `rest`. Repeatable and ordered — the first advertised match wins, falling back to the card's advertised transports; a single value forces that transport |
| `--timeout` | Request timeout, e.g. `30s`, `2m` (default: no timeout) |
| `-e, --env` | Named environment from config file |
| `-c, --config` | Path to config file |
| `-V, --version` | Print version information |

**Canonical spellings & aliases.** The flags above marked with a second name
(e.g. `--agent-card`/`--endpoint`, `--task-id`, `--context-id`, `--a2a-version`,
and `--async` on `send`) are additive aliases matching the A2A spec / official
CLI vocabulary. Each alias binds to the same value as its original flag; when a
setting is given under two spellings on one command line the last one wins.
Precedence across sources is **flag > env > config-file > default**.

**Example: auth and service parameters**

```bash
a2acli send "Generate report" --service-url http://localhost:9001 \
  --auth "ApiKey secret-key-here" \
  --svc-param "tenant_id=123" \
  --svc-param "debug=true"
```

## Shell Completion

`a2acli` can generate completion scripts for bash, zsh, fish, and PowerShell.

### zsh

```bash
a2acli completion zsh > "${fpath[1]}/_a2acli"
```

Or for a single session:
```bash
source <(a2acli completion zsh)
```

### bash

```bash
a2acli completion bash > /etc/bash_completion.d/a2acli
```

Or for a single session:
```bash
source <(a2acli completion bash)
```

### fish

```bash
a2acli completion fish > ~/.config/fish/completions/a2acli.fish
```

### PowerShell

```powershell
a2acli completion powershell | Out-String | Invoke-Expression
```

## Agent & Automation

`a2acli` is designed to be driven by AI coding agents (Claude Code, Cursor, GitHub
Copilot CLI) as well as shell scripts.

### Non-Interactive Mode (`-n`)

The `-n` / `--no-tui` flag switches all output to newline-delimited JSON (NDJSON),
giving scripts and agents a stable, parseable stream. It can also be set via
`A2ACLI_NO_TUI=true` or `NO_COLOR=true`.

```bash
a2acli send "Write code" -o json
```

### Transport Selection

`a2acli` auto-selects the best available transport based on the agent's advertised
capabilities, in priority order: **gRPC > JSON-RPC > REST**. Override when needed:

```bash
a2acli send "Generate video" --transport grpc
```

`--transport` is repeatable and **ordered** to express a preference list rather
than a single override. The first requested transport the agent's card advertises
is chosen; if none match, selection falls back to the card's advertised transports
(same gRPC > JSON-RPC > REST priority). A single `--transport` still forces that
transport exactly as before, even if the card does not advertise it.

```bash
# Prefer gRPC, then fall back to JSON-RPC, then REST — whichever the card offers first
a2acli send "Generate video" --transport grpc --transport jsonrpc --transport rest
```

> When using `--protocol 0.3.0`, only `jsonrpc` is available. gRPC is disabled for
> legacy connections to prevent protobuf namespace conflicts.

### Proactive Error Hints

On failure, the CLI emits a `Hint:` to assist automated recovery:

```
Error: failed to resolve AgentCard: connection refused
Hint: Ensure the A2A server is running at http://localhost:9001
```

### Agent Skills

This repository ships three [`agentskills.io`](https://agentskills.io/) compliant agent skills in [`skills/`](../skills/):

- [`a2acli`](../skills/a2acli/SKILL.md) — Teaches agents how to drive `a2acli` using `--output json` (blocking by default; `--stream` for JSONL).
- [`a2a-expose`](../skills/a2a-expose/SKILL.md) — Guides agents in adding an A2A Protocol v1.0 exposure layer to an API or service.
- [`a2a-conformance`](../skills/a2a-conformance/SKILL.md) — Evaluates A2A servers against normative spec rules, stable check IDs, and TCK orchestration.

For full usage scenarios, prompt libraries, and authoring guidelines, see the [**Agent Skills Guide (`docs/SKILLS.md`)**](SKILLS.md).
