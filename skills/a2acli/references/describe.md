# describe — Fetch an Agent's AgentCard

Fetches the AgentCard from the A2A discovery endpoint (`/.well-known/agent-card.json`). Use before sending tasks to verify the agent's skills, advertised tenants, JWS signatures, transport capabilities, and auth requirements. Cached on disk (`$XDG_CACHE_HOME/a2acli/cards/`) with conditional HTTP `ETag` / `304 Not Modified` revalidation (bypass with `--no-cache`).

## Flags

| Flag | Description |
|---|---|
| `--extended` | Fetch the authenticated extended AgentCard via `GetExtendedAgentCard`. Requires a token; the agent must advertise `extendedAgentCard: true` in its public card. |
| `--verify-signature` | Cryptographically verify RFC 7515 JWS + RFC 8785 JCS signatures on the AgentCard via `a2a-go/v2/a2acrypto`. |
| `--jwks-url` | Trusted JWKS URL allowlist for `--verify-signature` (repeatable). |
| `--public-key` | Path to a trusted PEM, JWK, or JWKS public key file for `--verify-signature`. |

## Usage

```bash
# Basic discovery
a2acli discover --service-url http://localhost:9001 --output json

# With auth (if the agent requires a token to expose its card)
a2acli discover --service-url http://localhost:9001 --token "<TOKEN>" --output json

# Fetch the richer extended card (authenticated callers)
a2acli discover --service-url https://agent.example.com --extended --output json

# Verify Signed Agent Card against a trusted JWKS or PEM key
a2acli discover --service-url https://agent.example.com \
  --verify-signature --jwks-url https://keys.example.com/.well-known/jwks.json --output json
```

## Output Schema

```json
{
  "name": "Example Agent",
  "description": "A helpful assistant",
  "url": "http://localhost:9001",
  "skills": [
    {
      "id": "reports",
      "name": "Generate Report",
      "description": "Generates a PDF report"
    }
  ],
  "defaultInputModes": ["text/plain"],
  "defaultOutputModes": ["text/plain"]
}
```

Use the `skills[].id` values as the `--skill` argument to `send`.
Use the transport fields to understand whether `grpc`, `jsonrpc`, or `rest` is available.
