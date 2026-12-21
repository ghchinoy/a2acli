// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	sdkoauth "github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/ghchinoy/a2acli/internal/oauth"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

var (
	serviceURL       string
	skillID          string
	authToken        string
	bearerToken      string
	apiKey           string
	targetTaskID     string
	refTaskID        string
	contextID        string
	strictMode       bool
	outDir           string
	outFile          string
	instructionFile  string
	disableTUI       bool
	outputMode       string
	requestTimeout   time.Duration
	wait             bool
	stream           bool
	getWait          bool
	pollInterval     time.Duration
	historyLen       int
	immediate        bool
	verbose          bool
	showFull         bool
	discoverExtended bool
	noCache          bool
	transports       []string
	protocol         string
	authHeaders      []string
	svcParams        []string
	extensions       []string

	rootCmd = &cobra.Command{
		Use:   "a2acli",
		Short: "A2A CLI Client",
		// Cobra's default error/usage dump is suppressed so usage errors are
		// reported through the single machine-readable error envelope and exit
		// with code 2 (SPEC §11.6). See the rootCmd.Execute() handler in main().
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	// Command group IDs for help organization
	GroupDiscovery = "discovery"
	GroupMessaging = "messaging"
	GroupSystem    = "system"
	GroupServer    = "server"
)

// CLI-local error codes (SPEC §11.4 / Appendix D). These live in the
// A2ACLI_ERR_ namespace and are emitted, unchanged, in the machine-readable
// error envelope. Conditions the A2A protocol already names carry the
// protocol's own error rather than an A2ACLI_ERR_ code.
const (
	ErrUsage              = "A2ACLI_ERR_USAGE"               // invalid arguments, flags, or flag combination (exit 2)
	ErrCardNotFound       = "A2ACLI_ERR_CARD_NOT_FOUND"      // --agent-card ref could not be resolved
	ErrCardInvalid        = "A2ACLI_ERR_CARD_INVALID"        // card fetched but malformed/schema-invalid
	ErrUnreachable        = "A2ACLI_ERR_UNREACHABLE"         // agent unreachable — DNS, connection, or TLS
	ErrCredentialsMissing = "A2ACLI_ERR_CREDENTIALS_MISSING" // credentials required but not supplied
	ErrAuthFailed         = "A2ACLI_ERR_AUTH_FAILED"         // credentials supplied but rejected
	ErrTimeout            = "A2ACLI_ERR_TIMEOUT"             // --timeout expired before a terminal state
	ErrInternal           = "A2ACLI_ERR_INTERNAL"            // unexpected tool-side failure / no better code
)

// ErrFailedPrecondition names a client-side precondition failure — e.g. an
// attempt to continue a task that is already in a terminal state. It is not an
// A2ACLI_ERR_ code: like the A2A protocol error names (§11.4), it carries the
// canonical classification the A2A conformance suite expects for this condition
// (gRPC FAILED_PRECONDITION / HTTP 400, see TaskNotCancelableError) so it is
// surfaced unchanged in the error envelope's code field rather than being
// remapped to A2ACLI_ERR_INTERNAL.
const ErrFailedPrecondition = "FAILED_PRECONDITION"

// errTaskTerminal is the sentinel wrapped by checkTaskContinuable when a task is
// in a terminal state. classifyError matches it to classify the failure as
// FAILED_PRECONDITION.
var errTaskTerminal = errors.New("task is in a terminal state and cannot be continued")

// errorEnvelope is the SPEC §11.4 / Appendix B machine-readable error shape.
// It is the ONLY schema the spec defines of its own; the payload is emitted on
// stdout in -o json mode while diagnostics stay on stderr (§11.1).
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string  `json:"code"`    // REQUIRED: A2A error name OR A2ACLI_ERR_<SYMBOL>
	Message string  `json:"message"` // REQUIRED: human-readable
	Hint    *string `json:"hint"`    // RECOMMENDED: actionable next step (may be null)
	A2ACode any     `json:"a2aCode"` // underlying transport-level code, else null
}

// exitCodeForError maps a CLI-local error code to a process exit code.
// Per SPEC §11.6: usage errors MUST exit 2, generic failures exit 1. The
// reserved codes 3/4/5 (unreachable/auth/timeout) are OPTIONAL; when a tool
// does not implement them it MUST report 1, which is what we do here. The
// A2ACLI_ERR_* code in the envelope still classifies the condition correctly.
func exitCodeForError(code string) int {
	switch code {
	case ErrUsage:
		return 2
	default:
		return 1
	}
}

// classifyError picks a CLI-local error code from an error's shape when the
// caller did not supply an explicit code.
func classifyError(err error) string {
	// SPEC §11.4: a condition the A2A protocol already names MUST carry the
	// protocol error name (e.g. TASK_NOT_FOUND, METHOD_NOT_FOUND) unchanged,
	// rather than being remapped into the A2ACLI_ERR_ namespace. Protocol
	// errors decoded by the SDK are *a2a.Error whose underlying sentinel maps
	// to a stable reason via a2a.ErrorReason. Transport/CLI-local failures
	// (connection refused, raw HTTP 401, timeouts) are not *a2a.Error and fall
	// through to the A2ACLI_ERR_ classification below.
	var ae *a2a.Error
	if errors.As(err, &ae) {
		return a2a.ErrorReason(ae.Err)
	}
	// A terminal-state task that cannot be continued is a precondition failure,
	// not an internal error (SPEC §11.4; gRPC FAILED_PRECONDITION / HTTP 400).
	if errors.Is(err, errTaskTerminal) {
		return ErrFailedPrecondition
	}
	switch {
	case is401(err):
		return ErrAuthFailed
	case isUnreachable(err):
		return ErrUnreachable
	case isTimeout(err):
		return ErrTimeout
	default:
		return ErrInternal
	}
}

// a2aCodeFromError surfaces the underlying transport-level code when one is
// discernible from the error, else nil (rendered as JSON null).
func a2aCodeFromError(err error) any {
	if is401(err) {
		return 401
	}
	return nil
}

// buildErrorEnvelope constructs the spec error envelope for a failure.
func buildErrorEnvelope(code, message, hint string, err error) errorEnvelope {
	var hintPtr *string
	if hint != "" {
		h := hint
		hintPtr = &h
	}
	return errorEnvelope{Error: errorBody{
		Code:    code,
		Message: message,
		Hint:    hintPtr,
		A2ACode: a2aCodeFromError(err),
	}}
}

// marshalSendResult renders a `send` result as the A2A protocol's App-B
// SendMessageResponse wrapper (SPEC §11.3 L421 / Appendix B L567): {"task":…}
// for a Task, {"message":…} for a Message. a2a.StreamResponse is the SDK's
// discriminated union that produces exactly this shape.
func marshalSendResult(result a2a.SendMessageResult) ([]byte, error) {
	return json.MarshalIndent(a2a.StreamResponse{Event: result}, "", "  ")
}

func fatalf(format string, err error, hint string) {
	fatalCode("", format, err, hint)
}

func fatalCode(code string, format string, err error, hint string) {
	if outputMode == "" {
		resolveOutputMode()
	}

	msg := fmt.Sprintf(format+": %v", err)
	if err == nil {
		msg = format
	}

	if code == "" {
		code = classifyError(err)
	}

	if outputMode == "json" || disableTUI {
		// The error envelope IS the structured payload — emit it on stdout so
		// -o json consumers can parse it (SPEC §11.1 / §11.4).
		b, _ := json.Marshal(buildErrorEnvelope(code, msg, hint, err))
		_, _ = fmt.Fprintln(os.Stdout, string(b))
	} else {
		fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
		if hint != "" {
			fmt.Fprintf(os.Stderr, "Hint: %s\n", hint)
		}
	}
	os.Exit(exitCodeForError(code))
}

// isUnreachable reports whether an error indicates the agent or its card could
// not be reached — DNS, connection, or TLS failure.
func isUnreachable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, p := range []string{
		"connection refused",
		"no such host",
		"dial tcp",
		"network is unreachable",
		"no route to host",
		"connection reset",
		"server misbehaving",
		"tls:",
		"x509:",
		"certificate",
	} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// is401 reports whether an error is an HTTP 401 Unauthorized response.
func is401(err error) bool {
	return err != nil && strings.Contains(err.Error(), "401")
}

// isTimeout reports whether an error indicates a request or context timeout.
func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "timeout") || strings.Contains(s, "deadline exceeded")
}

// isExtensionRequired reports whether an error indicates the server rejected
// the request because a required A2A extension was not activated.
func isExtensionRequired(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, a2a.ErrExtensionSupportRequired) {
		return true
	}
	var ae *a2a.Error
	if errors.As(err, &ae) && a2a.ErrorReason(ae.Err) == "EXTENSION_SUPPORT_REQUIRED" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "extension support required")
}

// extensionHintFromCard generates an actionable hint listing required A2A
// extensions declared on the AgentCard when a server returns
// ExtensionSupportRequiredError.
func extensionHintFromCard(card *a2a.AgentCard) string {
	if card != nil {
		var required []string
		for _, ext := range card.Capabilities.Extensions {
			if ext.Required && strings.TrimSpace(ext.URI) != "" {
				required = append(required, strings.TrimSpace(ext.URI))
			}
		}
		if len(required) > 0 {
			return fmt.Sprintf("This agent requires A2A extension(s): %s. Activate with --extension %s",
				strings.Join(required, ", "), required[0])
		}
	}
	return "Activate the required A2A extension URI with --extension <uri> (inspect capabilities via 'a2acli discover')"
}

// protocolErrorHint chooses the most actionable hint for a failed protocol call.
func protocolErrorHint(err error, card *a2a.AgentCard, fallback string) string {
	var signInErr *sdkoauth.SignInRequiredError
	switch {
	case errors.As(err, &signInErr):
		return fmt.Sprintf("OAuth sign-in required. Run 'a2acli auth login -u %s' (or add --device for headless terminals)", serviceURL)
	case isExtensionRequired(err):
		return extensionHintFromCard(card)
	case is401(err):
		return authHintFromCard(card)
	default:
		return fallback
	}
}

// normalizeExtensions trims whitespace, splits comma-separated lists, and
// deduplicates non-empty extension URIs while preserving order.
func normalizeExtensions(exts []string) []string {
	seen := make(map[string]struct{}, len(exts))
	var out []string
	for _, raw := range exts {
		for _, part := range strings.Split(raw, ",") {
			uri := strings.TrimSpace(part)
			if uri == "" {
				continue
			}
			if _, ok := seen[uri]; ok {
				continue
			}
			seen[uri] = struct{}{}
			out = append(out, uri)
		}
	}
	return out
}

// authHintFromCard generates an actionable authentication hint based on the
// AgentCard's declared security schemes. Called when a protocol call returns 401.
func authHintFromCard(card *a2a.AgentCard) string {
	if card == nil || len(card.SecuritySchemes) == 0 {
		return "Check your --token or --auth flags"
	}
	for name, scheme := range card.SecuritySchemes {
		switch s := scheme.(type) {
		case a2a.OAuth2SecurityScheme:
			_ = s
			// Check if a stored token exists but may be expired.
			if stored, err := oauth.LoadValidToken(context.Background(), serviceURL); err == nil && stored != nil {
				if stored.IsExpired() {
					return fmt.Sprintf("Stored token for %s is expired. Run: a2acli auth login -u %s", serviceURL, serviceURL)
				}
				return fmt.Sprintf("OAuth token present but rejected (%s). Run: a2acli auth login -u %s to re-authenticate", name, serviceURL)
			}
			return fmt.Sprintf("This agent requires OAuth 2.1 authentication (%s). Run: a2acli auth login -u %s", name, serviceURL)
		case a2a.HTTPAuthSecurityScheme:
			return fmt.Sprintf("This agent requires %s authentication (%s). Pass via --token <value>", s.Scheme, name)
		case a2a.APIKeySecurityScheme:
			return fmt.Sprintf("This agent requires an API key (%s). Pass via --auth \"%s: <key>\"", name, s.Name)
		}
	}
	return "Check your --token or --auth flags"
}

// verboseLog writes a diagnostic line to stderr when --verbose is active.
// Output always goes to stderr so it never pollutes --output json stdout.
func verboseLog(format string, args ...any) {
	if !verbose {
		return
	}
	fmt.Fprintf(os.Stderr, "[verbose] "+format+"\n", args...)
}

func init() {
	// A2A SDK v0 and v1 packages both register a2a.proto which causes a panic
	// if not ignored.
	_ = os.Setenv("GOLANG_PROTOBUF_REGISTRATION_CONFLICT", "ignore")

	rootCmd.AddGroup(
		&cobra.Group{ID: GroupDiscovery, Title: "Discovery & Identity:"},
		&cobra.Group{ID: GroupMessaging, Title: "Messaging & Tasks:"},
		&cobra.Group{ID: GroupServer, Title: "Server & Mocking:"},
		&cobra.Group{ID: GroupSystem, Title: "Client Configuration:"},
	)
	rootCmd.SetHelpFunc(colorizedHelpFunc)
}

type paramInterceptor struct {
	a2aclient.PassthroughInterceptor
	token       string
	bearer      string
	apiKey      string
	apiKeyLoc   string // "header", "query", or "cookie" (A2A §4.5.2)
	apiKeyName  string // header/query/cookie parameter name
	authHeaders []string
	svcParams   []string
	extensions  []string
}

func (i *paramInterceptor) Before(ctx context.Context, req *a2aclient.Request) (context.Context, any, error) {
	exts := normalizeExtensions(i.extensions)
	if i.token != "" || i.bearer != "" || i.apiKey != "" || len(i.authHeaders) > 0 || len(i.svcParams) > 0 || len(exts) > 0 {
		if req.ServiceParams == nil {
			req.ServiceParams = make(a2aclient.ServiceParams)
		}
		// SPEC §12.1: --bearer attaches Authorization: Bearer <token> and is the
		// canonical flag. When both --bearer and the legacy --token are supplied,
		// --bearer wins so exactly one Authorization value is emitted (never two,
		// which would be undefined on the wire).
		if i.bearer != "" {
			req.ServiceParams["authorization"] = append(req.ServiceParams["authorization"], "Bearer "+i.bearer)
		} else if i.token != "" {
			req.ServiceParams["authorization"] = append(req.ServiceParams["authorization"], "Bearer "+i.token)
		}
		// SPEC §12.1: --api-key is attached per the card's declared scheme —
		// an HTTP header (default X-Api-Key), a cookie, or a query parameter
		// (A2A §4.5.2). ServiceParams keys become HTTP headers on the wire.
		if i.apiKey != "" {
			switch i.apiKeyLoc {
			case string(a2a.APIKeySecuritySchemeLocationCookie):
				req.ServiceParams["Cookie"] = append(req.ServiceParams["Cookie"], i.apiKeyName+"="+i.apiKey)
			case string(a2a.APIKeySecuritySchemeLocationQuery):
				req.BaseURL = appendQueryParam(req.BaseURL, i.apiKeyName, i.apiKey)
			default: // header (and default)
				req.ServiceParams[i.apiKeyName] = append(req.ServiceParams[i.apiKeyName], i.apiKey)
			}
		}
		if len(i.authHeaders) > 0 {
			req.ServiceParams["authorization"] = append(req.ServiceParams["authorization"], i.authHeaders...)
		}
		for _, param := range i.svcParams {
			parts := strings.SplitN(param, "=", 2)
			if len(parts) == 2 {
				req.ServiceParams[parts[0]] = append(req.ServiceParams[parts[0]], parts[1])
			} else {
				req.ServiceParams[param] = append(req.ServiceParams[param], "")
			}
		}
		if len(exts) > 0 {
			req.ServiceParams.Append(a2a.SvcParamExtensions, strings.Join(exts, ", "))
		}
	}
	return ctx, nil, nil
}

// apiKeyAttachment determines where an --api-key credential is carried, based on
// the agent card's declared API-key security scheme (A2A §4.5.2 permits header,
// query, or cookie). When the card declares no API-key scheme it defaults to the
// HTTP header X-Api-Key (SPEC §12.1). It returns the location and parameter name.
//
// Selection is deterministic even when a card declares more than one
// APIKeySecurityScheme (SecuritySchemes is a map, so raw iteration order is
// nondeterministic across runs). The rule is:
//  1. Prefer an API-key scheme named by the card's SecurityRequirements — the
//     requirements are what actually apply to requests. Requirement options are
//     evaluated in declared list order; within an option, matching scheme names
//     are sorted so ties are broken deterministically.
//  2. Otherwise fall back to the first APIKeySecurityScheme in SecuritySchemes
//     by sorted scheme name.
//  3. Otherwise default to the HTTP header X-Api-Key.
func apiKeyAttachment(card *a2a.AgentCard) (location, name string) {
	if card == nil {
		return string(a2a.APIKeySecuritySchemeLocationHeader), "X-Api-Key"
	}

	// (1) Prefer a scheme referenced by the card's security requirements.
	for _, req := range card.SecurityRequirements {
		names := make([]string, 0, len(req))
		for schemeName := range req {
			if _, ok := card.SecuritySchemes[schemeName].(a2a.APIKeySecurityScheme); ok {
				names = append(names, string(schemeName))
			}
		}
		if len(names) > 0 {
			sort.Strings(names)
			return apiKeySchemeAttachment(card.SecuritySchemes[a2a.SecuritySchemeName(names[0])].(a2a.APIKeySecurityScheme))
		}
	}

	// (2) Fall back to the first APIKeySecurityScheme by sorted scheme name.
	names := make([]string, 0, len(card.SecuritySchemes))
	for schemeName, scheme := range card.SecuritySchemes {
		if _, ok := scheme.(a2a.APIKeySecurityScheme); ok {
			names = append(names, string(schemeName))
		}
	}
	if len(names) > 0 {
		sort.Strings(names)
		return apiKeySchemeAttachment(card.SecuritySchemes[a2a.SecuritySchemeName(names[0])].(a2a.APIKeySecurityScheme))
	}

	// (3) No API-key scheme declared.
	return string(a2a.APIKeySecuritySchemeLocationHeader), "X-Api-Key"
}

// apiKeySchemeAttachment returns the location and parameter name for a single
// APIKeySecurityScheme, applying the X-Api-Key header defaults when the scheme
// leaves them unset.
func apiKeySchemeAttachment(s a2a.APIKeySecurityScheme) (location, name string) {
	loc := string(s.Location)
	n := s.Name
	if loc == "" {
		loc = string(a2a.APIKeySecuritySchemeLocationHeader)
	}
	if n == "" {
		n = "X-Api-Key"
	}
	return loc, n
}

// appendQueryParam adds key=value to a URL's query string, preserving any
// existing query. On a parse failure it returns the URL unchanged.
func appendQueryParam(rawURL, key, value string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String()
}

func getResolver() *agentcard.Resolver {
	t := requestTimeout
	if t == 0 {
		t = 30 * time.Second
	}
	verboseLog("resolving agent card from %s (timeout: %s)", serviceURL, t)
	// Always parse with the v0 compat parser, mirroring OFFICIAL
	// (a2a-cli/internal/cli/client.go). The compat parser is a strict
	// superset of DefaultCardParser: it accepts OpenAPI-style security
	// schemes (e.g. {"type":"http","scheme":"bearer","bearerFormat":"JWT"})
	// AND the proto-wrapper form ({"httpAuthSecurityScheme": {...}}) AND
	// cards with no security schemes. DefaultCardParser rejects the
	// OpenAPI-style form, so gating the compat parser behind --protocol 0.3.x
	// caused spec/A2A-v0.3 AgentCards to be rejected in the default path.
	// Parser selection is independent of --protocol's transport/version
	// effects (see createClient), which remain intact.
	return &agentcard.Resolver{
		Client:     &http.Client{Timeout: t},
		CardParser: a2av0.NewAgentCardParser(),
	}
}

func resolveAgentCard(ctx context.Context, targetURL string) (*a2a.AgentCard, error) {
	var prev *cachedCard
	if !noCache {
		if cached, fresh, err := loadCachedCardEntry(targetURL); err == nil && cached != nil {
			if fresh {
				verboseLog("using cached AgentCard for %s (fetched %s ago)", targetURL, time.Since(cached.FetchedAt).Round(time.Second))
				return cached.Card, nil
			}
			// Keep expired entry so fetchAgentCardWithETag can send If-None-Match.
			prev = cached
		}
	}

	card, etag, err := fetchAgentCardWithETag(ctx, targetURL, prev)
	if err != nil {
		return nil, err
	}

	if err := saveCachedCardWithETag(targetURL, card, etag); err != nil {
		verboseLog("failed to save AgentCard to disk cache: %v", err)
	}

	return card, nil
}

func buildTransportFactoryOption(selectedTransport a2a.TransportProtocol, httpClient *http.Client) (a2aclient.FactoryOption, error) {
	isLegacy03 := protocol == "0.3.0" || strings.HasPrefix(protocol, "0.3")
	switch selectedTransport {
	case a2a.TransportProtocolGRPC:
		if isLegacy03 {
			return nil, fmt.Errorf("A2A 0.3.0 gRPC transport is not supported in this CLI build to prevent protobuf conflicts")
		}
		return a2agrpc.WithGRPCTransport(), nil
	case a2a.TransportProtocolHTTPJSON:
		if isLegacy03 {
			return nil, fmt.Errorf("A2A 0.3.0 does not support REST transport in this CLI")
		}
		return a2aclient.WithRESTTransport(httpClient), nil
	default:
		if isLegacy03 {
			return a2aclient.WithCompatTransport("0.3.0", a2a.TransportProtocolJSONRPC, a2av0.NewJSONRPCTransportFactory(a2av0.JSONRPCTransportConfig{Client: httpClient})), nil
		}
		return a2aclient.WithJSONRPCTransport(httpClient), nil
	}
}

func createClient(ctx context.Context, card *a2a.AgentCard) (*a2aclient.Client, error) {
	httpClient := &http.Client{Timeout: 15 * time.Minute}

	// Determine transport, honoring an ordered --transport preference list (A3).
	selectedTransport, forced, err := selectTransport(transports, card)
	if err != nil {
		return nil, err
	}

	transportOpt, err := buildTransportFactoryOption(selectedTransport, httpClient)
	if err != nil {
		return nil, err
	}

	if !forced {
		verboseLog("auto-selected transport: %s", selectedTransport)
		if outputMode == "tui" && verbose {
			fmt.Printf("Auto-selected transport: %s\n", StyleAccent.Render(string(selectedTransport)))
		}
	} else {
		verboseLog("forcing transport: %s", selectedTransport)
		if outputMode == "tui" && verbose {
			fmt.Printf("Forcing transport: %s\n", StyleAccent.Render(string(selectedTransport)))
		}
	}

	// Auto-use stored OAuth token when no explicit --token is given.
	resolvedToken := authToken
	if resolvedToken == "" {
		if stored, err := oauth.LoadValidToken(ctx, serviceURL); err == nil && stored != nil && !stored.IsExpired() {
			resolvedToken = stored.AccessToken
			verboseLog("using stored OAuth token for %s (expires %s)", serviceURL, stored.ExpiresAt.Format("15:04:05"))
		}
	}

	exts := normalizeExtensions(extensions)
	opts := []a2aclient.FactoryOption{transportOpt}
	if resolvedToken == "" && bearerToken == "" && apiKey == "" && len(authHeaders) == 0 {
		if mgr, _, mgrErr := newCLIOAuthManager(); mgrErr == nil {
			opts = append(opts, a2aclient.WithPlugins(mgr.Plugin()))
		}
	}
	if resolvedToken != "" || bearerToken != "" || apiKey != "" || len(authHeaders) > 0 || len(svcParams) > 0 || len(exts) > 0 {
		apiKeyLoc, apiKeyName := apiKeyAttachment(card)
		if bearerToken != "" {
			verboseLog("attaching bearer credential (value redacted)")
		}
		if apiKey != "" {
			verboseLog("attaching api-key credential via %s %q (value redacted)", apiKeyLoc, apiKeyName)
		}
		if len(exts) > 0 {
			verboseLog("activating extension(s) via %s: %s", a2a.SvcParamExtensions, strings.Join(exts, ", "))
		}
		opts = append(opts, a2aclient.WithCallInterceptors(&paramInterceptor{
			token:       resolvedToken,
			bearer:      bearerToken,
			apiKey:      apiKey,
			apiKeyLoc:   apiKeyLoc,
			apiKeyName:  apiKeyName,
			authHeaders: authHeaders,
			svcParams:   svcParams,
			extensions:  exts,
		}))
	}
	effectiveCard := cardWithTenantOverride(card, tenantID)
	if tenantID != "" {
		verboseLog("propagating tenant %q across A2A requests", tenantID)
	}
	return a2aclient.NewFromCard(withTenantContext(ctx), effectiveCard, opts...)
}

// isTTY reports whether stdout is an interactive terminal.
// Used to decide whether to render the Bubble Tea TUI.
func isTTY() bool {
	return isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
}

// isStdinPiped reports whether stdin is being piped (not a terminal).
// Used to decide whether 'send' can read its message from stdin.
// This is intentionally separate from isTTY: when running
//
//	echo "msg" | a2acli send --env mithlond --wait
//
// stdout is still a terminal (isTTY returns true) but stdin is a pipe.
func isStdinPiped() bool {
	return !isatty.IsTerminal(os.Stdin.Fd()) && !isatty.IsCygwinTerminal(os.Stdin.Fd())
}

// resolveOutputMode determines the effective output mode from flags and env vars.
// Priority: --output flag > -n/--no-tui > A2ACLI_NO_TUI env > NO_COLOR env > no-TTY > default (tui)
func resolveOutputMode() {
	// -o jsonl is accepted as an alias for the machine-readable JSON form
	// (Roadmap A1 / OFFICIAL vocabulary text|json|jsonl). OURS already emits
	// JSONL from -o json under --stream and a single JSON document otherwise, so
	// jsonl maps onto the existing json behavior.
	if strings.EqualFold(outputMode, "jsonl") {
		outputMode = "json"
	}
	switch outputMode {
	case "tui", "text", "json", "compact":
		// explicit --output value is valid; honour it even in a non-TTY context
		// (the user knows what they asked for)
	case "":
		// not explicitly set — derive from signals, most-specific first
		if disableTUI {
			outputMode = "json"
		} else if os.Getenv("A2ACLI_NO_TUI") == "true" {
			outputMode = "json"
		} else if os.Getenv("NO_COLOR") != "" {
			outputMode = "text"
		} else if os.Getenv("CI") != "" {
			// Standard CI env var: degrade to text so streaming still works
			outputMode = "text"
		} else if !isTTY() {
			// No interactive terminal: degrade to text so streaming events
			// print line-by-line rather than aborting with "could not open a new TTY"
			outputMode = "text"
			verboseLog("no TTY detected — degrading from tui to text mode")
		} else {
			outputMode = "tui"
		}
	default:
		fmt.Fprintf(os.Stderr, "Error: invalid --output value %q (must be tui, text, json, jsonl, or compact)\n", outputMode)
		os.Exit(1)
	}
	// Sync disableTUI for any existing code that checks it directly.
	// text mode and tui mode both leave disableTUI=false; only json sets it true.
	disableTUI = (outputMode == "json")
	// Also honour A2ACLI_VERBOSE env var.
	if os.Getenv("A2ACLI_VERBOSE") == "true" {
		verbose = true
	}
	verboseLog("output mode: %s, protocol: %s, transport: %v, timeout: %s",
		outputMode, protocol, transports, requestTimeout)
}

// runText prints a human-readable stream of events to stdout without the Bubble Tea TUI.
// Used when --output text is set.
func runText(stream chan streamMsg, outDir string) (streamSummary, error) {
	var summary streamSummary
	for msg := range stream {
		if msg.Err != nil {
			return summary, msg.Err
		}
		summary.events++
		if msg.Event != nil {
			info := msg.Event.TaskInfo()
			if info.TaskID != "" {
				summary.taskID = string(info.TaskID)
			}
			if info.ContextID != "" {
				summary.contextID = info.ContextID
			}
		}

		switch e := msg.Event.(type) {
		case *a2a.TaskStatusUpdateEvent:
			verboseLog("event: TaskStatusUpdate state=%s", e.Status.State)
			fmt.Printf("Status: %s\n", e.Status.State)
		case *a2a.TaskArtifactUpdateEvent:
			verboseLog("event: TaskArtifactUpdate artifact=%q append=%v lastChunk=%v",
				e.Artifact.Name, e.Append, e.LastChunk)
			fmt.Printf("Artifact: %s\n", e.Artifact.Name)
			for _, p := range e.Artifact.Parts {
				if tp, ok := p.Content.(a2a.Text); ok {
					fmt.Println(string(tp))
				}
			}
			if outDir != "" || outFile != "" {
				_, _ = saveArtifact(outDir, outFile, *e.Artifact, 0)
			}
		}
	}

	printContinuationFooter(summary.taskID, summary.contextID)
	return summary, nil
}

func fetchExtendedCard(ctx context.Context, card *a2a.AgentCard) *a2a.AgentCard {
	verboseLog("requesting extended AgentCard")
	if !card.Capabilities.ExtendedAgentCard {
		fatalf("extended card not supported", fmt.Errorf("serviceURL=%s", serviceURL),
			"The AgentCard does not advertise ExtendedAgentCard: true in its capabilities.")
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	extCard, err := client.GetExtendedAgentCard(ctx, &a2a.GetExtendedAgentCardRequest{})
	if err != nil {
		hint := "Verify your credentials or server availability"
		if is401(err) {
			hint = "Requesting the extended card requires authentication. Run 'a2acli auth login' or pass --token"
		}
		fatalf("GetExtendedAgentCard failed", err, hint)
	}
	verboseLog("resolved extended AgentCard: name=%q version=%q skills=%d",
		extCard.Name, extCard.Version, len(extCard.Skills))
	return extCard
}

func printSecurityScheme(name string, scheme a2a.SecurityScheme) {
	switch s := scheme.(type) {
	case a2a.HTTPAuthSecurityScheme:
		label := s.Scheme
		if s.BearerFormat != "" {
			label += " (" + s.BearerFormat + ")"
		}
		fmt.Printf("  %s: http/%s\n", StyleID.Render(name), label)
		fmt.Printf("    %s\n", StyleMuted.Render("Hint: pass via --token <value>"))
		verboseLog("security scheme %q: http scheme=%s bearerFormat=%s", name, s.Scheme, s.BearerFormat)
	case a2a.OAuth2SecurityScheme:
		fmt.Printf("  %s: oauth2\n", StyleID.Render(name))
		if s.Oauth2MetadataURL != "" {
			fmt.Printf("    %s %s\n", StyleMuted.Render("Metadata URL:"), s.Oauth2MetadataURL)
		}
		switch f := s.Flows.(type) {
		case a2a.AuthorizationCodeOAuthFlow:
			fmt.Printf("    %s authorization_code\n", StyleMuted.Render("Flow:        "))
			if f.TokenURL != "" {
				fmt.Printf("    %s %s\n", StyleMuted.Render("Token URL:   "), f.TokenURL)
			}
			if f.AuthorizationURL != "" {
				fmt.Printf("    %s %s\n", StyleMuted.Render("Auth URL:    "), f.AuthorizationURL)
			}
		case a2a.ClientCredentialsOAuthFlow:
			fmt.Printf("    %s client_credentials\n", StyleMuted.Render("Flow:        "))
			if f.TokenURL != "" {
				fmt.Printf("    %s %s\n", StyleMuted.Render("Token URL:   "), f.TokenURL)
			}
		case a2a.DeviceCodeOAuthFlow:
			fmt.Printf("    %s device_code\n", StyleMuted.Render("Flow:        "))
			if f.TokenURL != "" {
				fmt.Printf("    %s %s\n", StyleMuted.Render("Token URL:   "), f.TokenURL)
			}
		}
		fmt.Printf("    %s\n", StyleMuted.Render(fmt.Sprintf("Hint: run 'a2acli auth login -u %s' or pass via --token <jwt>", serviceURL)))
		verboseLog("security scheme %q: oauth2 metadataURL=%s flows=%T", name, s.Oauth2MetadataURL, s.Flows)
	case a2a.APIKeySecurityScheme:
		fmt.Printf("  %s: apiKey in %s (header: %s)\n", StyleID.Render(name), s.Location, s.Name)
		fmt.Printf("    %s\n", StyleMuted.Render(fmt.Sprintf("Hint: pass via --auth %q", s.Name+": <key>")))
		verboseLog("security scheme %q: apiKey location=%s name=%s", name, s.Location, s.Name)
	case a2a.OpenIDConnectSecurityScheme:
		fmt.Printf("  %s: openIdConnect\n", StyleID.Render(name))
		if s.OpenIDConnectURL != "" {
			fmt.Printf("    %s %s\n", StyleMuted.Render("Discovery:"), s.OpenIDConnectURL)
		}
		verboseLog("security scheme %q: openIdConnect url=%s", name, s.OpenIDConnectURL)
	case a2a.MutualTLSSecurityScheme:
		fmt.Printf("  %s: mutualTLS\n", StyleID.Render(name))
		verboseLog("security scheme %q: mutualTLS", name)
	default:
		fmt.Printf("  %s: (unrecognised scheme type %T)\n", StyleID.Render(name), scheme)
	}
}

func printSkills(skills []a2a.AgentSkill) {
	if len(skills) == 0 {
		return
	}
	fmt.Printf("\n%s\n", StyleAccent.Render("Skills:"))
	for _, s := range skills {
		fmt.Printf("  - [%s] %s\n", StyleID.Render(s.ID), StyleCommand.Render(s.Name))
		if s.Description != "" {
			fmt.Printf("    %s %s\n", StyleMuted.Render("Description:"), s.Description)
		}
		if len(s.SecurityRequirements) > 0 {
			for _, req := range s.SecurityRequirements {
				for schemeName, scopes := range req {
					if len(scopes) > 0 {
						fmt.Printf("    %s %s [scopes: %s]\n", StyleMuted.Render("Security:"), StyleID.Render(string(schemeName)), strings.Join(scopes, ", "))
					} else {
						fmt.Printf("    %s %s\n", StyleMuted.Render("Security:"), StyleID.Render(string(schemeName)))
					}
				}
			}
		}
	}
}

func runDescribe(_ *cobra.Command, args []string) {
	ctx := withTenantContext(context.Background())

	if len(args) > 0 && args[0] != "" {
		serviceURL = args[0]
	}

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Ensure the A2A server is running at "+serviceURL+" or specify --service-url / -u")
	}
	verboseLog("resolved AgentCard: name=%q version=%q skills=%d interfaces=%d",
		card.Name, card.Version, len(card.Skills), len(card.SupportedInterfaces))

	if discoverExtended {
		card = fetchExtendedCard(ctx, card)
	}

	var sigResults []signatureCheckResult
	if discoverVerifySignature {
		var rawCard json.RawMessage
		if discoverExtended {
			rawCard, err = json.Marshal(card)
		} else {
			rawCard, err = fetchRawAgentCard(ctx, serviceURL)
		}
		if err != nil {
			fatalCode(ErrCardInvalid, "failed to fetch raw AgentCard for signature verification", err,
				"Verify the AgentCard endpoint is reachable")
		}
		sigResults, err = verifyAgentCardSignatures(ctx, rawCard, card, discoverJWKSURLs, discoverPublicKeyPath)
		if err != nil {
			fatalCode(ErrCardInvalid, "AgentCard signature verification failed", err,
				"Pass a trusted --jwks-url <url> or --public-key <file> matching the card's signing key")
		}
	}

	if disableTUI {
		b, err := json.MarshalIndent(card, "", "  ")
		if err == nil {
			fmt.Println(string(b))
		}
		return
	}

	fmt.Printf("%s %s\n", StyleMuted.Render("Agent:"), StyleAccent.Render(card.Name))
	if card.Version != "" {
		fmt.Printf("%s %s\n", StyleMuted.Render("Version:"), card.Version)
	}
	if card.Description != "" {
		fmt.Printf("%s %s\n", StyleMuted.Render("Description:"), card.Description)
	}

	var formats []string
	seenFormats := make(map[string]bool)
	for _, iface := range card.SupportedInterfaces {
		b := string(iface.ProtocolBinding)
		if b != "" && !seenFormats[b] {
			seenFormats[b] = true
			formats = append(formats, b)
		}
	}
	if len(formats) > 0 {
		fmt.Printf("%s %s\n", StyleMuted.Render("Supported Bindings:"), StyleCommand.Render(strings.Join(formats, ", ")))
	}
	if tenants := interfaceTenants(card); len(tenants) > 0 {
		fmt.Printf("%s %s\n", StyleMuted.Render("Tenants:"), StyleID.Render(strings.Join(tenants, ", ")))
	}
	printCardSignatures(card)
	if len(sigResults) > 0 {
		printSignatureVerification(sigResults)
	}

	streamingVal := StyleMuted.Render("false")
	if card.Capabilities.Streaming {
		streamingVal = StylePass.Render("true")
	}
	fmt.Printf("%s [Streaming: %s]\n", StyleMuted.Render("Capabilities:"), streamingVal)

	if len(card.SecuritySchemes) > 0 {
		fmt.Printf("\n%s\n", StyleAccent.Render("Security Schemes:"))
		for name, scheme := range card.SecuritySchemes {
			printSecurityScheme(string(name), scheme)
		}
	}

	printSkills(card.Skills)
}

func handleSendImmediate(ctx context.Context, client *a2aclient.Client, params *a2a.SendMessageRequest, card *a2a.AgentCard) {
	params.Config = buildSendConfig(true)
	result, err := client.SendMessage(ctx, params)
	if err != nil {
		hint := protocolErrorHint(err, card, "Check service connectivity or skill availability")
		fatalf("SendMessage failed", err, hint)
	}
	if outputMode == "json" {
		// SPEC §11.3 (L421) / Appendix B (L567): `send` MUST emit the A2A
		// protocol's SendMessageResponse wrapper — {"task":…} or {"message":…}.
		b, _ := marshalSendResult(result)
		fmt.Println(string(b))
	} else if task, ok := result.(*a2a.Task); ok {
		fmt.Printf("Task submitted: %s\n", task.ID)
		if task.ContextID != "" {
			fmt.Printf("Context ID:     %s\n", task.ContextID)
		}
		fmt.Printf("\nUse 'a2acli subscribe %s' to follow progress\n", task.ID)
		if task.ContextID != "" {
			fmt.Printf("Use 'a2acli send --context %s \"...\"' to continue this conversation\n", task.ContextID)
		}
	}
}

func handleSendWait(ctx context.Context, client *a2aclient.Client, params *a2a.SendMessageRequest, card *a2a.AgentCard) {
	params.Config = buildSendConfig(false)
	if outputMode == "tui" {
		fmt.Printf("Invoking A2A Service (Blocking)...\n\n")
	}
	result, err := client.SendMessage(ctx, params)
	if err != nil {
		hint := protocolErrorHint(err, card, "Check service connectivity or skill availability")
		fatalf("SendMessage failed", err, hint)
	}
	if outputMode == "json" {
		// SPEC §11.3 (L421) / Appendix B (L567): `send` MUST emit the A2A
		// protocol's SendMessageResponse wrapper — {"task":…} or {"message":…}.
		b, _ := marshalSendResult(result)
		fmt.Println(string(b))
		if task, ok := result.(*a2a.Task); ok && (outDir != "" || outFile != "") {
			for i, art := range task.Artifacts {
				_, _ = saveArtifact(outDir, outFile, *art, i)
			}
		}
		return
	}
	if task, ok := result.(*a2a.Task); ok {
		displayTaskResult(task, outDir)
		printContinuationFooter(string(task.ID), task.ContextID)
	} else if msg, ok := result.(*a2a.Message); ok {
		fmt.Printf("Received simple message from agent (Task ID: %s)\n", msg.TaskID)
		for _, p := range msg.Parts {
			if tp, ok := p.Content.(a2a.Text); ok {
				fmt.Printf("Agent: %s\n", string(tp))
			}
		}
		printContinuationFooter(string(msg.TaskID), msg.ContextID)
	} else {
		fmt.Printf("Unknown result type received: %T\n", result)
	}
}

func resolveSendMessageText(args []string) string {
	var messageText string
	if len(args) == 0 {
		// No positional arg — read from stdin (only reachable when stdin is not a TTY)
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			fatalf("failed to read message from stdin", err, "Ensure stdin is readable or provide the message as an argument")
		}
		messageText = strings.TrimRight(string(data), "\r\n")
		verboseLog("read message from stdin: %d bytes", len(messageText))
	} else {
		messageText = args[0]
	}

	if instructionFile != "" {
		content, err := os.ReadFile(instructionFile)
		if err != nil {
			fatalf("failed to read instruction file %q", err, "Verify the file path exists and is readable")
		}
		messageText = fmt.Sprintf("%s\n\nSupplemental Instructions:\n%s", messageText, string(content))
	}
	return messageText
}

func attachTaskContext(ctx context.Context, client *a2aclient.Client, msg *a2a.Message) {
	if targetTaskID != "" {
		msg.TaskID = a2a.TaskID(targetTaskID)
		verboseLog("continuing task: %s", targetTaskID)

		// Pre-flight GetTask check to validate task state and auto-populate context ID
		t, getErr := client.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(targetTaskID)})
		if getErr == nil && t != nil {
			if contextID == "" && t.ContextID != "" {
				contextID = t.ContextID
			}
			if checkErr := checkTaskContinuable(t); checkErr != nil {
				if strictMode {
					// Empty code → classifyError maps errTaskTerminal to
					// FAILED_PRECONDITION (was A2ACLI_ERR_INTERNAL).
					fatalCode("", "cannot continue task", checkErr,
						fmt.Sprintf("Use --context %s to continue the conversation thread", t.ContextID))
				}
				fmt.Fprintf(os.Stderr, "Warning: %v. Use --context %s to continue the conversation thread.\n\n", checkErr, t.ContextID)
			}
		}

		if !disableTUI {
			fmt.Printf("Continuing Task: %s\n", targetTaskID)
		}
	}

	if contextID != "" {
		msg.ContextID = contextID
		verboseLog("setting context ID: %s", contextID)
		if !disableTUI {
			fmt.Printf("Context ID: %s\n", contextID)
		}
	}

	if refTaskID != "" {
		msg.ReferenceTasks = []a2a.TaskID{a2a.TaskID(refTaskID)}
		verboseLog("referencing task: %s", refTaskID)
		if !disableTUI {
			fmt.Printf("Referencing Task: %s\n", refTaskID)
		}
	}
}

func renderStream(events chan streamMsg, outDir string) (streamSummary, error) {
	switch outputMode {
	case "json":
		return runRaw(events, outDir)
	case "text":
		return runText(events, outDir)
	case "compact":
		return runCompact(events, outDir)
	default:
		return runTUI(events)
	}
}

func runSend(cmd *cobra.Command, args []string) {
	if err := validateOutDir(outDir); err != nil {
		fatalCode(ErrUsage, "invalid --out-dir / -d argument", err, "Use -o or --output to set output format (tui/text/json)")
	}

	messageText := resolveSendMessageText(args)
	ctx := withTenantContext(cmd.Context())

	if structuredInputArg != "" {
		extensions = append(extensions, structuredinput.URI)
	}

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Check --service-url or A2ACLI_SERVICE_URL")
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	// If replying to an input-required task with --structured-input and no
	// explicit --input-id, check the pending structured input request ID first.
	if structuredInputArg != "" && structuredInputID == "" && targetTaskID != "" {
		if t, getErr := client.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(targetTaskID)}); getErr == nil && t != nil {
			if pending, pErr := structuredinput.PendingRequest(t); pErr == nil && pending != nil && pending.ID != "" {
				structuredInputID = pending.ID
				verboseLog("auto-populated structured input request ID %q from task %s", structuredInputID, targetTaskID)
			}
		}
	}

	msg, err := buildMessage(messageText)
	if err != nil {
		fatalf("failed to build message", err, "Check --json/--parts/--attach/--data/--structured-input flags for valid input")
	}

	attachTaskContext(ctx, client, msg)

	params := &a2a.SendMessageRequest{
		Message: msg,
	}
	if modes := normalizeStringList(acceptModes); len(modes) > 0 {
		params.Config = &a2a.SendMessageConfig{AcceptedOutputModes: modes}
	}
	if skillID != "" {
		params.Metadata = map[string]any{"skillId": skillID}
		verboseLog("targeting skill: %s", skillID)
	}
	verboseLog("sending message: text_len=%d task=%q context=%q ref=%q immediate=%v stream=%v",
		len(messageText), targetTaskID, contextID, refTaskID, immediate, stream)

	// --immediate: fire-and-forget — return the task ID without waiting or streaming
	if immediate {
		handleSendImmediate(ctx, client, params, card)
		return
	}

	// Default (SPEC §11.3): block and emit a single terminal document. Streaming
	// is caller-controlled and MUST be requested explicitly via --stream; it is
	// never inferred from configuration, an environment variable, or a TTY.
	if !stream {
		handleSendWait(ctx, client, params, card)
		return
	}

	// --stream: follow live updates (JSONL in -o json).
	if outputMode == "tui" {
		fmt.Printf("Invoking A2A Service (Streaming)...\n\n")
	}

	events := make(chan streamMsg)
	go func() {
		defer close(events)
		for event, err := range client.SendStreamingMessage(ctx, params) {
			events <- streamMsg{Event: event, Err: err}
			if err != nil {
				return
			}
		}
	}()

	summary, renderErr := renderStream(events, outDir)
	if renderErr != nil {
		// Route through classifyError (empty code) so a mid-stream unreachable /
		// timeout failure gets the correct A2ACLI_ERR_* code instead of always
		// being reported as A2ACLI_ERR_INTERNAL.
		fatalCode("", "streaming failed", renderErr, "Ensure the service is accessible and the task is active")
	}

	if summary.events == 0 {
		fatalCode(ErrInternal, "agent returned no events", fmt.Errorf("stream closed with 0 events received"),
			"The agent did not emit any status or artifact events. Verify that the task is active or use --context for multi-turn conversations.")
	}
}

func runWatch(_ *cobra.Command, args []string) {
	if err := validateOutDir(outDir); err != nil {
		fatalCode(ErrUsage, "invalid --out-dir / -d argument", err, "Use -o or --output to set output format (tui/text/json)")
	}

	taskID := args[0]
	ctx := context.Background()

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Check --service-url or A2ACLI_SERVICE_URL")
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	if outputMode == "tui" {
		fmt.Printf("Subscribing to Task %s ...\n\n", taskID)
	}

	tid := a2a.TaskID(taskID)

	task, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: tid})
	if err != nil {
		fatalf("failed to retrieve task status", err, "If using an in-memory store, task history is lost on server restart")
	}

	if task.Status.State == a2a.TaskStateCompleted || task.Status.State == a2a.TaskStateFailed || task.Status.State == a2a.TaskStateRejected {
		displayTaskResult(task, outDir)
		return
	}

	if outputMode == "tui" {
		fmt.Println("Task is active. Connecting to stream...")
	}

	stream := make(chan streamMsg)
	go func() {
		defer close(stream)
		for event, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: tid}) {
			stream <- streamMsg{Event: event, Err: err}
			if err != nil {
				return
			}
		}
	}()

	if _, err := renderStream(stream, outDir); err != nil {
		fatalCode("", "subscription stream failed", err, "Ensure the service is accessible and the task is active")
	}
}

func runGet(cmd *cobra.Command, args []string) {
	if err := validateOutDir(outDir); err != nil {
		fatalCode(ErrUsage, "invalid --out-dir / -d argument", err, "Use -o or --output to set output format (tui/text/json)")
	}

	taskID := args[0]
	ctx := context.Background()
	verboseLog("GetTask: %s", taskID)

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Check --service-url or A2ACLI_SERVICE_URL")
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	tid := a2a.TaskID(taskID)

	// Default outDir for 'download' command if neither is specified
	if cmd.Name() == "download" || cmd.Name() == "retrieve" {
		if outDir == "" && outFile == "" {
			outDir = "."
		}
	}

	req := &a2a.GetTaskRequest{ID: tid}
	// --history <n> requests up to n history messages (A2A historyLength). It is
	// sent only when explicitly given, so default behavior is unchanged (A4).
	historyRequested := flagChanged(cmd, "history")
	if historyRequested {
		h := historyLen
		req.HistoryLength = &h
	}

	var task *a2a.Task
	if getWait {
		// --wait: poll until terminal/interrupted (SPEC §9.3). The overall wait
		// budget is --timeout; when unset (0), poll until a terminal state or the
		// process is interrupted.
		pollCtx := ctx
		if requestTimeout > 0 {
			var cancel context.CancelFunc
			pollCtx, cancel = context.WithTimeout(ctx, requestTimeout)
			defer cancel()
		}
		verboseLog("polling task %s every %s until terminal/interrupted", taskID, pollInterval)
		task, err = waitForTask(pollCtx, client, req, pollInterval)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				fatalCode(ErrTimeout, "timed out waiting for task", err, "Increase --timeout, or verify the agent is making progress")
			}
			hint := protocolErrorHint(err, card, "Check the task ID or verify the server state")
			fatalf("failed while polling task", err, hint)
		}
	} else {
		task, err = client.GetTask(ctx, req)
		if err != nil {
			hint := protocolErrorHint(err, card, "Check the task ID or verify the server state")
			fatalf("failed to retrieve task", err, hint)
		}
	}
	verboseLog("GetTask response: state=%s artifacts=%d history=%d", task.Status.State, len(task.Artifacts), len(task.History))

	if disableTUI {
		b, err := json.MarshalIndent(task, "", "  ")
		if err == nil {
			fmt.Println(string(b))
		}
		if outDir != "" || outFile != "" {
			for i, art := range task.Artifacts {
				_, _ = saveArtifact(outDir, outFile, *art, i)
			}
		}
		return
	}

	// --history: surface the conversation history in human-readable modes. In
	// -o json the History field is already part of the marshaled Task, and the
	// compact renderer prints history itself, so only the default/text path needs
	// this explicit block.
	if historyRequested && outputMode != "compact" && len(task.History) > 0 {
		printTaskHistory(task.History)
	}

	// Always display the full result (which handles saving now!)
	displayTaskResult(task, outDir)
}

// flagChanged reports whether the named flag exists on cmd and was set on the
// command line. It avoids pflag's stderr warning when the flag is not defined
// for a command (e.g. runGet is shared with the download command).
func flagChanged(cmd *cobra.Command, name string) bool {
	f := cmd.Flags().Lookup(name)
	return f != nil && f.Changed
}

// printTaskHistory renders a task's message history as plain text (Roadmap A4).
func printTaskHistory(history []*a2a.Message) {
	fmt.Printf("\n%s\n", StyleAccent.Render(fmt.Sprintf("--- HISTORY (%d message(s)) ---", len(history))))
	for _, m := range history {
		if m == nil {
			continue
		}
		role := strings.ToLower(string(m.Role))
		role = strings.TrimPrefix(role, "role_")
		for _, p := range m.Parts {
			if tp, ok := p.Content.(a2a.Text); ok {
				fmt.Printf("[%s] %s\n", role, string(tp))
			}
		}
	}
}

func runCancel(_ *cobra.Command, args []string) {
	taskID := args[0]
	ctx := withTenantContext(context.Background())
	verboseLog("CancelTask: %s", taskID)

	meta, err := parseMetadataFlags(cancelMetadata)
	if err != nil {
		fatalCode(ErrUsage, "invalid --metadata argument", err, "Pass --metadata key=value or --metadata '{\"reason\":\"...\"}'")
	}

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Check --service-url or A2ACLI_SERVICE_URL")
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	tid := a2a.TaskID(taskID)

	task, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: tid, Metadata: meta})
	if err != nil {
		hint := protocolErrorHint(err, card, "Check the task ID or verify the server state")
		fatalf("failed to cancel task", err, hint)
	}
	verboseLog("CancelTask response: state=%s", task.Status.State)

	if disableTUI {
		b, err := json.MarshalIndent(task, "", "  ")
		if err == nil {
			fmt.Println(string(b))
		}
		return
	}

	fmt.Printf("Task %s has been requested to cancel. Current state: %s\n", task.ID, task.Status.State)
}

// resolveCredentials fills the canonical credential flags from their env
// equivalents when the flag was not passed (SPEC §7.2 L191 / §12.1). Precedence
// is flag > environment variable: a non-empty flag value is left untouched, so
// an explicit --bearer/--api-key overrides A2ACLI_BEARER/A2ACLI_API_KEY. The
// values are never logged (SPEC §12.1 redaction MUST).
func resolveCredentials() {
	if bearerToken == "" {
		bearerToken = os.Getenv("A2ACLI_BEARER")
	}
	if apiKey == "" {
		apiKey = os.Getenv("A2ACLI_API_KEY")
	}
}

func main() {
	cobra.OnInitialize(initConfig, resolveAliasEnv, resolveTenantEnv, resolveOutputMode, resolveCredentials)

	addGlobalFlags(rootCmd)

	rootCmd.Flags().BoolP("version", "V", false, "Print version information")

	var describeCmd = &cobra.Command{
		Use:     "discover [url]",
		Aliases: []string{"describe"},
		GroupID: GroupDiscovery,
		Short:   "Discover and display the agent card",
		Long: `Retrieve and display the A2A AgentCard for the target service.

The AgentCard contains the agent's identity, description, supported 
interface protocols (e.g., JSON-RPC), and available skills. It also 
lists any security requirements for each skill.

The agent URL can be passed as an optional positional argument or via --service-url / -u.

Use --extended to fetch the richer, authenticated AgentCard via the
GetExtendedAgentCard protocol RPC.

'describe' is accepted as a backwards-compatible alias.`,
		Example: `  a2acli discover
  a2acli discover http://localhost:9001
  a2acli discover --extended
  a2acli discover --service-url http://localhost:9001 --extended`,
		Args: cobra.MaximumNArgs(1),
		Run:  runDescribe,
	}
	addDiscoverFlags(describeCmd)

	var sendCmd = &cobra.Command{
		Use:     "send [message]",
		GroupID: GroupMessaging,
		Aliases: []string{"invoke", "SendMessage"},
		Short:   "Send a message to an agent (blocking by default)",
		Long: `Initiate a new task or continue an existing one by sending a message to the agent.

By default, this command blocks until the task reaches a terminal or
interrupted state and emits a single result document (a single JSON object in
-o json mode). To follow live updates as they arrive, pass --stream, which
emits a JSONL event stream in -o json mode (SPEC §11.3).

You can save artifacts produced by the task using the --out-dir flag.`,
		Example: `  a2acli send "Write a simple CLI in Go"
  a2acli send "Add error handling to that CLI" --context <contextID>
  a2acli send "Stream live updates" --stream
  a2acli send "Summarize this report" --skill summarize --ref <taskID>
  a2acli send "Generate report" --skill reports --out-dir ./reports`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 && !isStdinPiped() && !hasMultimodalInput() {
				return fmt.Errorf("message text required: provide as argument, pipe via stdin, or use --json/--parts/--attach/--data")
			}
			if len(args) > 1 {
				return fmt.Errorf("accepts at most 1 arg, received %d", len(args))
			}
			return nil
		},
		Run: runSend,
	}

	var watchCmd = &cobra.Command{
		Use:     "subscribe [taskID]",
		GroupID: GroupMessaging,
		Aliases: []string{"watch", "resume", "SubscribeToTask"},
		Short:   "Subscribe to an active task's streaming updates",
		Long: `Connect to an active task's event stream to receive real-time updates.

This is useful for resuming observation of a long-running task or 
watching a task initiated by another client. If the task is 
already completed, the command will display the final results.

'watch' is accepted as a backwards-compatible alias.`,
		Example: `  a2acli subscribe <taskID>
  a2acli subscribe <taskID> --output json
  a2acli subscribe <taskID> --out-dir ./artifacts`,
		Args: cobra.ExactArgs(1),
		Run:  runWatch,
	}

	var getCmd = &cobra.Command{
		Use:     "get [taskID]",
		GroupID: GroupMessaging,
		Aliases: []string{"status", "GetTask"},
		Short:   "Get the status of a task",
		Long: `Retrieve the current state and results of a task.

Displays the task status (e.g., active, completed, failed) and a 
preview of any artifacts produced. Use the --out-dir flag to 
download artifacts to a directory.`,
		Example: `  a2acli get <taskID>
  a2acli get <taskID> --no-tui
  a2acli get <taskID> --out-dir ./status`,
		Args: cobra.ExactArgs(1),
		Run:  runGet,
	}

	var versionCmd = &cobra.Command{
		Use:     "version",
		GroupID: GroupSystem,
		Short:   "Print the version number of a2acli",
		Args:    cobra.NoArgs,
		Run:     runVersion,
	}

	sendCmd.Flags().StringVarP(&skillID, "skill", "s", "", "Skill ID")
	sendCmd.Flags().StringVarP(&outDir, "out-dir", "d", "", "Directory to save artifacts to")
	sendCmd.Flags().StringVarP(&outFile, "file", "f", "", "Specific filename to save the artifact to")
	sendCmd.Flags().StringVarP(&instructionFile, "instruction-file", "i", "", "Path to a file with supplemental instructions")
	sendCmd.Flags().BoolVar(&stream, "stream", false, "Follow live updates as a JSONL event stream (opt-in; SPEC §11.3). Default blocks and emits a single JSON document.")
	// --wait/--sync are retained as hidden, deprecated aliases: blocking is now
	// the default, so they are accepted (no-op) to avoid breaking existing users.
	sendCmd.Flags().BoolVarP(&wait, "wait", "w", false, "Deprecated: blocking is now the default (this flag is a no-op).")
	sendCmd.Flags().BoolVar(&wait, "sync", false, "Deprecated alias for --wait (no-op; blocking is the default).")
	_ = sendCmd.Flags().MarkHidden("wait")
	_ = sendCmd.Flags().MarkHidden("sync")
	sendCmd.Flags().BoolVar(&immediate, "immediate", false, "Fire-and-forget: submit task and return ID immediately without waiting or streaming")
	// --async is the canonical (spec/OFFICIAL) spelling of --immediate; both are
	// accepted and bound to the same variable (Roadmap A1).
	sendCmd.Flags().BoolVar(&immediate, "async", false, "Alias of --immediate: fire-and-forget submit, returning the task ID without waiting")
	sendCmd.Flags().BoolVar(&showFull, "full", false, "Show complete artifact content without truncating (default preview is 500 chars)")
	sendCmd.Flags().StringVar(&messagePartsJSON, "parts", "", "Message parts as a JSON array, e.g. '[{\"text\":\"hello\"},{\"data\":{\"k\":\"v\"}}]'")
	sendCmd.Flags().StringVar(&messageBodyJSON, "json", "", "Complete Message as a JSON object (overrides text arg and other input flags)")
	sendCmd.Flags().StringArrayVar(&attachFiles, "attach", nil, "Attach a file as a message part (repeatable; MIME type auto-detected)")
	sendCmd.Flags().StringArrayVar(&dataArgs, "data", nil, "Add a JSON value as a DataPart (repeatable)")
	sendCmd.Flags().StringSliceVar(&acceptModes, "accept", nil, "Accepted output MIME types for the agent response (repeatable or comma-separated)")
	sendCmd.Flags().StringVar(&structuredInputArg, "structured-input", "", "Structured input JSON response (or @file) for an input-required task (auto-activates structuredinput extension)")
	sendCmd.Flags().StringVar(&structuredInputID, "input-id", "", "Request ID for --structured-input (auto-detected from --task when omitted)")

	addSubscribeFlags(watchCmd)

	addGetFlags(getCmd)

	var downloadCmd = &cobra.Command{
		Use:     "download [taskID]",
		GroupID: GroupMessaging,
		Aliases: []string{"retrieve"},
		Short:   "Download artifacts from a task",
		Long: `Download all artifacts produced by a specific task.

This is a convenience command that retrieves the task and saves its 
artifacts to the current directory or a specified output directory.`,
		Example: `  a2acli download <taskID>
  a2acli download <taskID> --out-dir ./results
  a2acli download <taskID> --file output.txt`,
		Args: cobra.ExactArgs(1),
		Run:  runGet, // Reuse runGet which now handles outDir and outFile natively
	}
	downloadCmd.Flags().StringVarP(&outDir, "out-dir", "d", "", "Directory to save artifacts to")
	downloadCmd.Flags().StringVarP(&outFile, "file", "f", "", "Specific filename to save the artifact to")
	downloadCmd.Flags().BoolVar(&showFull, "full", false, "Show complete artifact content without truncating")

	var cancelCmd = &cobra.Command{
		Use:     "cancel [taskID]",
		GroupID: GroupMessaging,
		Aliases: []string{"terminate", "CancelTask"},
		Short:   "Cancel an active task",
		Long: `Request cancellation of an active task.

If the task is still running, the agent will attempt to stop its 
execution. This is a best-effort request and the task may 
already have completed or be in a non-cancelable state.`,
		Example: `  a2acli cancel <taskID>
  a2acli cancel <taskID> --no-tui`,
		Args: cobra.ExactArgs(1),
		Run:  runCancel,
	}
	addCancelFlags(cancelCmd)

	rootCmd.Run = func(cmd *cobra.Command, _ []string) {
		if v, _ := cmd.Flags().GetBool("version"); v {
			runVersion(cmd, nil)
			return
		}
		_ = cmd.Help()
	}

	rootCmd.AddCommand(describeCmd, sendCmd, setupChatCmd(), watchCmd, getCmd, downloadCmd, cancelCmd, setupConfigCmd(), versionCmd, setupServeCmd(), setupListCmd(), setupPushConfigCmd(), setupConformanceCmd(), setupA2UICmd(), setupAuthCmd())
	// Roadmap B: additive noun-verb grammar (`card get`, `task <verb>`) that aliases
	// the flat verbs above. The flat verbs remain registered and unchanged.
	rootCmd.AddCommand(setupNounVerbCommands()...)
	if err := rootCmd.Execute(); err != nil {
		fatalCode(ErrUsage, "command execution failed", err, "")
	}
}

type streamSummary struct {
	taskID    string
	contextID string
	events    int
}

func checkTaskContinuable(task *a2a.Task) error {
	if task == nil || task.Status.State == "" {
		return nil
	}
	if task.Status.State.Terminal() {
		return fmt.Errorf("task %s (state %s): %w", task.ID, task.Status.State, errTaskTerminal)
	}
	return nil
}

func printContinuationFooter(taskID, contextID string) {
	if disableTUI || outputMode == "json" {
		return
	}
	if taskID == "" && contextID == "" {
		return
	}
	fmt.Println()
	if taskID != "" {
		fmt.Printf("Task ID:    %s\n", StyleID.Render(taskID))
	}
	if contextID != "" {
		fmt.Printf("Context ID: %s\n", StyleID.Render(contextID))
	}
	if contextID != "" {
		fmt.Printf("\nContinue this conversation:\n  a2acli send --context %s \"your next message\"\n", contextID)
	} else if taskID != "" {
		fmt.Printf("\nContinue this task:\n  a2acli send --task %s \"your next message\"\n", taskID)
	}
}

func runTUI(stream chan streamMsg) (streamSummary, error) {
	p := tea.NewProgram(initialModel(stream, outDir))
	finalModel, err := p.Run()
	if err != nil {
		return streamSummary{}, err
	}

	m, ok := finalModel.(model)
	if !ok {
		return streamSummary{}, fmt.Errorf("unexpected TUI model type")
	}

	if m.err != nil {
		return streamSummary{taskID: m.taskID, contextID: m.contextID, events: m.eventCount}, m.err
	}

	summary := streamSummary{
		taskID:    m.taskID,
		contextID: m.contextID,
		events:    m.eventCount,
	}

	printContinuationFooter(summary.taskID, summary.contextID)
	return summary, nil
}

func runRaw(stream chan streamMsg, outDir string) (streamSummary, error) {
	var summary streamSummary
	for msg := range stream {
		if msg.Err != nil {
			// Return the error so the caller can emit the spec error envelope
			// as the final JSONL line via fatalCode (SPEC §11.3, §11.4).
			return summary, msg.Err
		}
		summary.events++
		if msg.Event != nil {
			info := msg.Event.TaskInfo()
			if info.TaskID != "" {
				summary.taskID = string(info.TaskID)
			}
			if info.ContextID != "" {
				summary.contextID = info.ContextID
			}
		}

		switch e := msg.Event.(type) {
		case *a2a.TaskStatusUpdateEvent:
			verboseLog("event: TaskStatusUpdate state=%s", e.Status.State)
		case *a2a.TaskArtifactUpdateEvent:
			verboseLog("event: TaskArtifactUpdate artifact=%q append=%v lastChunk=%v",
				e.Artifact.Name, e.Append, e.LastChunk)
			if outDir != "" || outFile != "" {
				_, _ = saveArtifact(outDir, outFile, *e.Artifact, 0)
			}
		}

		b, err := json.Marshal(msg.Event)
		if err != nil {
			fmt.Fprintf(os.Stderr, "{\"error\": \"failed to encode event to json\"}\n")
			continue
		}
		fmt.Println(string(b))
	}

	return summary, nil
}

func displayCompactTask(task *a2a.Task, outDir string) {
	var hist []string
	for _, m := range task.History {
		role := strings.TrimPrefix(strings.ToLower(string(m.Role)), "role_")
		for _, p := range m.Parts {
			if tp, ok := p.Content.(a2a.Text); ok {
				hist = append(hist, fmt.Sprintf("[%s] %s", role, string(tp)))
			}
		}
	}
	renderCompactBlock(string(task.ID), task.ContextID, &task.Status, task.Artifacts, hist)
	saveAllArtifacts(task.Artifacts, outDir)
}

func saveAllArtifacts(artifacts []*a2a.Artifact, outDir string) {
	if outDir == "" && outFile == "" {
		return
	}
	for i, art := range artifacts {
		_, _ = saveArtifact(outDir, outFile, *art, i)
	}
}

func displayArtifactPart(art *a2a.Artifact, p *a2a.Part) bool {
	switch v := p.Content.(type) {
	case a2a.Data:
		prettyJSON, _ := json.MarshalIndent(v.Value, "", "  ")
		fmt.Printf("%s\n%s\n", StyleMuted.Render("Data (Preview):"), string(prettyJSON))
		return false
	case a2a.Text:
		content := string(v)
		if !showFull && len(content) > 500 {
			fmt.Printf("%s\n%s\n", StyleMuted.Render("Content (Preview):"), content[:500]+"... (truncated)")
			return true
		}
		label := "Content:"
		if !showFull {
			label = "Content (Preview):"
		}
		fmt.Printf("%s\n%s\n", StyleMuted.Render(label), content)
		return false
	case a2a.Raw:
		mediaType := p.MediaType
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		fname := p.Filename
		if fname == "" {
			fname = art.Name + mimeToExt(mediaType)
		}
		fmt.Printf("%s %s (%d bytes)\n",
			StyleMuted.Render("Binary:"), StyleArtifact.Render(fname), len(v))
		return true
	case a2a.URL:
		fmt.Printf("%s %s\n", StyleMuted.Render("URL:"), StyleArtifact.Render(string(v)))
		if p.MediaType != "" {
			fmt.Printf("%s %s\n", StyleMuted.Render("Type:"), p.MediaType)
		}
		return true
	}
	return false
}

func displayTaskResult(task *a2a.Task, outDir string) {
	if outputMode == "compact" {
		displayCompactTask(task, outDir)
		return
	}
	if disableTUI {
		b, err := json.MarshalIndent(task, "", "  ")
		if err == nil {
			fmt.Println(string(b))
		}
		saveAllArtifacts(task.Artifacts, outDir)
		return
	}

	state := string(task.Status.State)
	var stateStyle ttyStyle
	switch task.Status.State {
	case a2a.TaskStateCompleted:
		stateStyle = StylePass
	case a2a.TaskStateFailed, a2a.TaskStateRejected:
		stateStyle = StyleFail
	default:
		stateStyle = StyleWarn
	}

	fmt.Printf("Task Status: [%s]\n", stateStyle.Render(state))
	renderStructuredInputPrompt(task)

	if len(task.Artifacts) == 0 {
		fmt.Println("No artifacts produced.")
		return
	}

	fmt.Printf("\n%s\n", StyleAccent.Render(fmt.Sprintf("--- %d ARTIFACT(S) AVAILABLE ---", len(task.Artifacts))))

	for i, art := range task.Artifacts {
		fmt.Printf("\nName: %s\n", StyleArtifact.Render(art.Name))
		if art.Description != "" {
			fmt.Printf("Description: %s\n", art.Description)
		}

		truncated := false
		for _, p := range art.Parts {
			if displayArtifactPart(art, p) {
				truncated = true
			}
		}

		if outDir != "" || outFile != "" {
			path, err := saveArtifact(outDir, outFile, *art, i)
			if err != nil {
				fmt.Printf("%s %v\n", StyleFail.Render("Error saving artifact:"), err)
			} else if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
				// URL fallback — download failed or --out-dir not set
				fmt.Printf("%s %s\n", StyleMuted.Render("URL (use --out-dir to download):"), StyleArtifact.Render(path))
			} else {
				fmt.Printf("%s %s\n", StyleAccent.Render(">> Saved to:"), StyleArtifact.Render(path))
			}
		} else if truncated {
			fmt.Printf("%s\n", StyleMuted.Render("(Hint: Use --full to show complete content, or --out-dir <path> to save binary/URL artifacts)"))
		}
	}
	fmt.Printf("\n%s\n", StyleAccent.Render("------------------------------"))
}

// mimeToExt returns a file extension for a MIME type, e.g. "audio/mpeg" → ".mp3".
// Falls back to ".bin" for unknown binary types.
func mimeToExt(mediaType string) string {
	// Strip parameters ("audio/mpeg; charset=..." → "audio/mpeg")
	if idx := strings.Index(mediaType, ";"); idx >= 0 {
		mediaType = strings.TrimSpace(mediaType[:idx])
	}
	switch strings.ToLower(mediaType) {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "audio/flac":
		return ".flac"
	case "audio/aac":
		return ".aac"
	case "audio/mp4":
		return ".m4a"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "application/pdf":
		return ".pdf"
	case "application/json":
		return ".json"
	case "text/plain":
		return ".txt"
	case "text/html":
		return ".html"
	case "text/csv":
		return ".csv"
	case "application/zip":
		return ".zip"
	}
	// Try stdlib mime package for anything else.
	exts, _ := mime.ExtensionsByType(mediaType)
	if len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

// downloadURL fetches content from a URL, forwarding auth headers if set.
// On failure it returns the URL string and a nil error so callers can
// surface the URL as a fallback rather than treating it as an error.
func downloadURL(rawURL string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	// Forward auth if configured — note: pre-signed GCS URLs reject an
	// Authorization header, so only add it for non-GCS hosts.
	if authToken != "" && !strings.Contains(rawURL, "storage.googleapis.com") {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, 0, resp.ContentLength)
	tmp := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			break
		}
	}
	return buf, nil
}

func validateOutDir(dir string) error {
	if dir == "" {
		return nil
	}
	lower := strings.ToLower(strings.TrimSpace(dir))
	if lower == "json" || lower == "text" || lower == "tui" || lower == "ndjson" {
		return fmt.Errorf("invalid directory name %q: did you mean -o or --output %s?", dir, lower)
	}
	return nil
}

func saveArtifact(outDir, outFile string, artifact a2a.Artifact, index int) (string, error) {
	// Determine the base path (before we know the extension from content type).
	basePath := func(ext string) string {
		if outFile != "" {
			fName := outFile
			if index > 0 {
				e := filepath.Ext(outFile)
				base := strings.TrimSuffix(outFile, e)
				fName = fmt.Sprintf("%s_%d%s", base, index, e)
			}
			if outDir != "" {
				return filepath.Join(outDir, fName)
			}
			return fName
		}
		dir := outDir
		if dir == "" {
			dir = "."
		}
		name := artifact.Name
		if name == "" {
			name = fmt.Sprintf("artifact_%d_%d", time.Now().Unix(), index)
		}
		// Append ext if not already present.
		if ext != "" && !strings.HasSuffix(strings.ToLower(name), strings.ToLower(ext)) {
			name += ext
		}
		return filepath.Join(dir, name)
	}

	var (
		path         string
		contentBytes []byte
		urlFallback  string // set when URL download was requested but --out-dir not given
	)

	for _, p := range artifact.Parts {
		switch v := p.Content.(type) {
		case a2a.Text:
			contentBytes = []byte(string(v))
			path = basePath("")

		case a2a.Data:
			prettyJSON, _ := json.MarshalIndent(v.Value, "", "  ")
			contentBytes = prettyJSON
			ext := ".json"
			if p.MediaType != "" {
				ext = mimeToExt(p.MediaType)
			}
			path = basePath(ext)

		case a2a.Raw:
			contentBytes = []byte(v)
			ext := ".bin"
			if p.Filename != "" {
				if e := filepath.Ext(p.Filename); e != "" {
					ext = e
				}
			}
			if p.MediaType != "" {
				ext = mimeToExt(p.MediaType)
			}
			verboseLog("saveArtifact: Raw part %d bytes mediaType=%q ext=%s", len(contentBytes), p.MediaType, ext)
			path = basePath(ext)

		case a2a.URL:
			rawURL := string(v)
			verboseLog("saveArtifact: URL part %s mediaType=%q", rawURL, p.MediaType)
			if outDir != "" || outFile != "" {
				// Attempt download.
				data, err := downloadURL(rawURL)
				if err != nil {
					verboseLog("saveArtifact: URL download failed: %v — printing URL instead", err)
					urlFallback = rawURL
				} else {
					contentBytes = data
					ext := ".bin"
					if p.MediaType != "" {
						ext = mimeToExt(p.MediaType)
					} else if p.Filename != "" {
						if e := filepath.Ext(p.Filename); e != "" {
							ext = e
						}
					}
					path = basePath(ext)
				}
			} else {
				urlFallback = rawURL
			}
		}
	}

	// If we only have a URL fallback (no --out-dir, or download failed), return
	// it as a "path" so callers can surface it.
	if urlFallback != "" && contentBytes == nil {
		return urlFallback, nil
	}

	if len(contentBytes) == 0 || path == "" {
		return "", fmt.Errorf("no saveable content in artifact")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, contentBytes, 0644); err != nil {
		return "", err
	}
	return path, nil
}
