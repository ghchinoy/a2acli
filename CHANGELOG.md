# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and [Common Changelog](https://common-changelog.org/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [2.5.0] - 2026-12-21

### Added

- **Interactive Chat REPL (`[a2ac-srx]`):** Add `a2acli chat [url]` (alias `repl`, flag `--skill/-s`) powered by Bubble Tea v2 (`charm.land/bubbletea/v2` + `bubbles/v2/{textinput,spinner}`) for interactive multi-turn conversations, with automatic `contextID` continuity, active `taskID` retention on `input-required`/`auth-required`, slash commands (`/help`, `/card`, `/context`, `/new`, `/exit`), and a line-oriented fallback for non-TTY, `-o text`, `-o json`, and piped stdin.
- **SDK OAuth Manager & Device Grant (`[a2ac-xpd]`):** Adopt `a2a-go/v2/a2aclient/oauth` (`oauth.Manager` + `Plugin()`) backed by a `0600` XDG `FileGrantStore` (`$XDG_CONFIG_HOME/a2acli/oauth-grants`), add RFC 9728 Protected Resource Metadata discovery, and add `--device` (RFC 8628 Device Authorization Grant for headless/SSH terminals), `--issuer`, and `--scope` flags to `a2acli auth login`, while keeping legacy Mithlond CIMD loopback PKCE as a fallback, surfacing actionable hints on `SignInRequiredError`, and covering the full flow with an offline `oauthtest` e2e suite.
- **Conditional `ETag` AgentCard Caching (`[a2ac-xpd]`):** Store HTTP `ETag` alongside cached AgentCards and revalidate expired entries with `If-None-Match` (`304 Not Modified`) before re-downloading card payloads.

### Changed

- **Charm v2 TUI & Styling Migration (`[a2ac-qhj]`):** Migrate TUI and terminal styling dependencies from deprecated `github.com/charmbracelet/{bubbletea,bubbles,lipgloss}` v1 packages to `charm.land/{bubbletea,bubbles,lipgloss}/v2` (`bubbletea/v2 v2.4.1`, `bubbles/v2 v2.2.2`, `lipgloss/v2 v2.1.1`) and apply semantic Ayu `Style*` tokens to `a2acli discover` output, with automatic ANSI-free plain-text degradation on non-TTY pipes, `NO_COLOR`, and `-o text`.

## [2.4.0] - 2026-12-20

### Added

- **A2A v1.0.1 Multi-Tenancy (`[a2ac-zur]`):** Add global `--tenant` flag, `A2ACLI_TENANT` environment variable, and `envs.<env>.tenant` config profile support (`config env add --tenant`, `config show`). Automatically propagates `AgentInterface.Tenant` advertised on AgentCards (with `--tenant` overriding cleanly across JSON-RPC, REST, and gRPC) and displays advertised tenants in `discover`.
- **Signed Agent Card Verification (`[a2ac-bj5]`):** Surface JWS signature metadata (`alg`, `kid`) in `discover`, and add `--verify-signature`, repeatable `--jwks-url` (trusted allowlist), and `--public-key` (PEM / JWK / JWKS file) flags to `discover`, `card get`, and `conformance`, backed by `a2a-go/v2/a2acrypto` (RFC 7515 JWS + RFC 8785 JCS).
- **A2A v1.0.1 / `a2a-go v2.8–2.9` Protocol Surfaces (`[a2ac-ddk]`):**
  - Add repeatable `--metadata` (`key=value` or JSON object) flag to `cancel` and `task cancel` (`CancelTaskRequest.Metadata`).
  - Add repeatable/comma-separated `--accept <mime-type>` flag to `send` (`SendMessageConfig.AcceptedOutputModes`).
  - Add `a2aext/structuredinput` support: automatically detect and render pending structured-input JSON Schemas and validation errors on `input-required` tasks, and add `--structured-input <json|@file>` + `--input-id` on `send` (auto-activating the extension via `A2A-Extensions` and auto-detecting the pending request ID when `--task` is provided).

### Changed

- Pin `ghchinoy/a2a-experiments` in `.github/workflows/conformance.yml` to verified commit `4ab5d9f` (`go 1.27.5` / `a2a-go/v2 v2.9.0`) and remove the obsolete local `replace`-directive workaround.

## [2.3.2] - 2026-12-20

### Added

- Add repeatable global `--extension <uri>` flag (also accepts comma-separated URIs) to activate A2A protocol extensions via the canonical `A2A-Extensions` service parameter header (`a2a.SvcParamExtensions`).
- Surface actionable `--extension` hints listing required extension URIs from the AgentCard when a server returns `EXTENSION_SUPPORT_REQUIRED` (`a2a.ErrExtensionSupportRequired`).

### Fixed

- Switch `a2acli a2ui validate` from legacy `X-A2A-Extensions` to canonical `A2A-Extensions` (`a2a.SvcParamExtensions`) and activate the extension before client construction so the header is reliably transmitted on the wire (`[a2ac-yn6]`).
- Build the TCK SUT into a temporary binary instead of launching via `go run` in `e2e/conformance_test.go` and wait on process teardown so child servers cannot leak ports `9999`/`9998` across local runs (`[a2ac-jsm]`).

## [2.3.1] - 2026-12-20

### Security

- **Go Stdlib & `x/net` CVEs:** Upgrade Go toolchain floor from `1.26.10` to `1.27.5` across root `go.mod`, `e2e/fixtures/v0_3_sut/go.mod`, and CI/release workflows, and upgrade `golang.org/x/net` from `v0.63.0` to `v0.65.0`, resolving all 6 reachable `govulncheck` symbol advisories (`GO-2026-7037`, `GO-2026-7038`, `GO-2026-7039`, `GO-2026-7049`, `GO-2026-7051`, `GO-2026-7052`).
- **Docs Site (`css-what`):** Add npm override `"css-what": ">=8.1.0"` in `docs-site/package.json` to resolve 6 moderate transitive `npm audit` advisories (`GHSA-4x64-245j-54h4`, `GHSA-2xp8-p559-r942`, `GHSA-9j36-46c5-8qff`) without downgrading Astro.

### Changed

- Upgrade direct Go dependencies: `google.golang.org/grpc` (`v1.85.0` → `v1.86.0`), `github.com/charmbracelet/bubbles` (`v1.0.0` → `v1.0.1`), `github.com/charmbracelet/bubbletea` (`v1.3.10` → `v1.3.11`), and `github.com/charmbracelet/lipgloss` (`v1.1.0` → `v1.1.1`), plus transitive dependencies including `github.com/xo/terminfo` (`v1.3.1`).
- Upgrade `docs-site` dependencies: `astro` (`^7.4.13` → `^7.5.2`) and `@astrojs/starlight` (`^0.43.1` → `^0.43.3`).

### Fixed

- Respect `XDG_CACHE_HOME` in AgentCard cache resolution (`getCacheDir`) on macOS and isolate e2e conformance tests with a per-run cache directory so unit tests cannot poison the user's AgentCard cache.
- Bound graceful HTTP shutdown in `a2acli serve` with a 5-second timeout (`context.WithTimeout`) so shutdown cannot hang on idle or stalled connections.
- Update `README.md` examples and AI coding agent instructions to reflect blocking-by-default `send` behavior and `--stream` for JSONL output instead of deprecated `--wait`.

## [2.3.0] - 2026-11-24

### Security

- Upgrade `github.com/a2aproject/a2a-go/v2` to `v2.9.0` and remediate Go and Node.js security advisories and October 2026 runtime floors.

### Fixed

- Resolve `golangci-lint` findings and Go readability nits across the CLI codebase.

## [2.2.0] - 2026-09-29

### Added

- Launch the Astro Starlight documentation site (`docs-site/`) with automated GitHub Pages deployment and `metadata.json` SHA-256 verification.
- Add noun-verb command grammar aliases (`card get`, `task get`, `task cancel`, `task list`, `task subscribe`, `task push-config`) alongside existing flat verbs.

### Changed

- Upgrade `github.com/a2aproject/a2a-go/v2` to `v2.6.0` (Go 1.26) and migrate deprecated GoReleaser configuration keys.

### Fixed

- Restore the vendored A2A v0.3.0 conformance test suite and accept OpenAPI-style AgentCard security schemes in the resolver.

[Unreleased]: https://github.com/ghchinoy/a2acli/compare/v2.5.0...HEAD
[2.5.0]: https://github.com/ghchinoy/a2acli/compare/v2.4.0...v2.5.0
[2.4.0]: https://github.com/ghchinoy/a2acli/compare/v2.3.2...v2.4.0
[2.3.2]: https://github.com/ghchinoy/a2acli/compare/v2.3.1...v2.3.2
[2.3.1]: https://github.com/ghchinoy/a2acli/compare/v2.3.0...v2.3.1
[2.3.0]: https://github.com/ghchinoy/a2acli/compare/v2.2.0...v2.3.0
[2.2.0]: https://github.com/ghchinoy/a2acli/releases/tag/v2.2.0
