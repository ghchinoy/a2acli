# auth — OAuth 2.1 Authentication

Manage OAuth 2.1 grants for A2A agents that require authentication via
`a2a-go/v2/a2aclient/oauth.Manager`. Grants are stored at
`$XDG_CONFIG_HOME/a2acli/oauth-grants/` (`0600` permissions) and attached /
refreshed automatically by all commands via `oauth.Manager.Plugin()` — no
`--token` flag needed after `auth login`.

## Subcommands

| Command | Description |
|---|---|
| `auth login` | Obtain a grant via Authorization Code + PKCE (browser) or `--device` (RFC 8628 headless/SSH) |
| `auth status` | Show stored grant/token validity, expiry, issuer, and scopes |
| `auth logout` | Delete the stored grant/token for a service |
| `auth token` | Print the raw access token (for scripting) |

## `auth login` Flags

| Flag | Description |
|---|---|
| `--device` | Use OAuth 2.0 Device Authorization Grant (RFC 8628) for headless/SSH terminals |
| `--issuer` | Override the OAuth Authorization Server issuer URL |
| `--scope` | Requested OAuth scopes (repeatable or comma-separated) |
| `--client-id` | Override the default CIMD client ID |

## The auth workflow

```bash
# 1. One-time interactive login (browser PKCE or --device on headless/SSH)
a2acli auth login --service-url https://agent.example.com
a2acli auth login --device --service-url https://agent.example.com

# 2. All subsequent commands auto-use the stored grant
a2acli send "hello" --service-url https://agent.example.com --output json
a2acli conformance --service-url https://agent.example.com --output json

# 3. Check grant validity
a2acli auth status --service-url https://agent.example.com --output json

# 4. Logout when done
a2acli auth logout --service-url https://agent.example.com
```

## Grant storage

`oauth.Manager` grants are stored as `0600` JSON files under
`$XDG_CONFIG_HOME/a2acli/oauth-grants/` (keyed by grant ID / resource). Legacy
inline-only AgentCard tokens fall back to `~/.config/a2acli/tokens/<host>.json`.

## For AI coding agents (non-interactive use)

`auth login` requires a browser and cannot run non-interactively. For automated
agent contexts (CI, coding agents), the pattern is:

```bash
# Human runs this once, interactively
a2acli auth login --service-url https://agent.example.com

# Agent retrieves the stored token for use in scripts
TOKEN=$(a2acli auth token --service-url https://agent.example.com)
a2acli send "do work" --service-url https://agent.example.com \
  --token "$TOKEN" --output json
```

If no valid token is stored and `auth login` cannot be run (non-interactive),
the agent should fail with a clear message rather than attempting to authenticate
itself. Coordinate with the human operator to pre-authenticate.

## With named environments

```bash
# Login using an environment name
a2acli auth login --env mithlond

# All commands with --env mithlond then auto-authenticate
a2acli send "name star silver quenya" --env mithlond --skill name-generate --output json
```

## How it works (`oauth.Manager` + RFC 9728 + CIMD)

`a2acli` uses `a2a-go/v2/a2aclient/oauth.Manager`:

1. Discovers the Authorization Server from the AgentCard's `OAuth2SecurityScheme` or RFC 9728 Protected Resource Metadata (`/.well-known/oauth-protected-resource`) and RFC 8414 server metadata.
2. Runs **Authorization Code + PKCE (S256)** on an ephemeral loopback listener (`127.0.0.1:0`), or **Device Authorization Grant (RFC 8628)** when `--device` is passed.
3. Persists the resulting grant (access + refresh tokens) under `$XDG_CONFIG_HOME/a2acli/oauth-grants/` (`0600`).
4. Installs `mgr.Plugin()` on every `a2aclient.Client` so tokens are attached and refreshed automatically; unauthenticated `401` challenges surface a `SignInRequiredError` with an actionable `a2acli auth login` hint.

`a2acli` uses its **CIMD** (Client ID Metadata Document) URL at
`https://ghchinoy.github.io/a2acli/metadata.json` as `DefaultClientID`. Only
legacy AgentCards declaring inline-only endpoints without an issuer/metadata
document fall back to the fixed `http://127.0.0.1:8080/callback` listener.
