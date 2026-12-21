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
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	sdkoauth "github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
	"github.com/ghchinoy/a2acli/internal/oauth"
	"github.com/spf13/cobra"
)

var (
	authClientID     string
	authClientSecret string
	authIssuer       string
	authDeviceFlow   bool
	authScopes       []string
)

// setupAuthCmd builds the `auth` command group.
func setupAuthCmd() *cobra.Command {
	authCmd := &cobra.Command{
		Use:     "auth",
		GroupID: GroupSystem,
		Short:   "Manage OAuth 2.1 authentication for A2A services",
		Long: `Obtain, inspect, and revoke OAuth 2.1 tokens for A2A services that
require authentication. Tokens are stored in ~/.config/a2acli/tokens/ (0600)
and used automatically by send/discover when present.

Client identity: a2acli uses the CIMD pattern — its client_id is the URL of its
own metadata document (` + oauth.CIMDURL + `).`,
	}

	// login
	loginCmd := &cobra.Command{
		Use:   "login",
		Short: "Obtain an OAuth 2.1 token for a service",
		Long: `Drive an OAuth 2.0/2.1 login flow against the service's advertised
authorization server (discovered from the AgentCard or RFC 9728 Protected
Resource Metadata via a2a-go's a2aclient/oauth.Manager).

Supports:
  - Authorization Code + PKCE (browser loopback redirect)
  - Device Authorization Grant (--device, RFC 8628) for headless/SSH terminals

Client identity defaults to a2acli's CIMD document (` + oauth.CIMDURL + `),
or can be overridden with --client-id and --issuer.`,
		Example: `  a2acli auth login --service-url https://eldamo.mithlond.com
  a2acli auth login --service-url https://agent.example.com --device
  a2acli auth login -u https://agent.example.com --issuer https://auth.example.com --client-id my-client`,
		Args: cobra.NoArgs,
		Run:  runAuthLogin,
	}
	loginCmd.Flags().StringVar(&authClientID, "client-id", "", "OAuth client ID (for pre-registered AS or client credentials)")
	loginCmd.Flags().StringVar(&authClientSecret, "client-secret", "", "Client secret for client credentials flow")
	loginCmd.Flags().StringVar(&authIssuer, "issuer", "", "Authorization Server issuer URL matching --client-id")
	loginCmd.Flags().BoolVar(&authDeviceFlow, "device", false, "Use OAuth 2.0 Device Authorization Grant (RFC 8628) for headless/SSH terminals")
	loginCmd.Flags().StringSliceVar(&authScopes, "scope", nil, "OAuth scope(s) to request (repeatable or comma-separated)")

	// status
	statusCmd := &cobra.Command{
		Use:     "status",
		Short:   "Show stored token status for a service",
		Example: `  a2acli auth status --service-url https://eldamo.mithlond.com`,
		Args:    cobra.NoArgs,
		Run:     runAuthStatus,
	}

	// logout
	logoutCmd := &cobra.Command{
		Use:     "logout",
		Short:   "Delete the stored token for a service",
		Example: `  a2acli auth logout --service-url https://eldamo.mithlond.com`,
		Args:    cobra.NoArgs,
		Run:     runAuthLogout,
	}

	// token (print raw JWT — for scripting, equivalent to make token)
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Print the stored access token (for scripting)",
		Args:  cobra.NoArgs,
		Long: `Print the raw JWT access token for the service. Equivalent to
'make token' in the service's own repo, but driven from a2acli's token store.
Exits non-zero if no valid token is stored.`,
		Example: `  a2acli auth token --service-url https://eldamo.mithlond.com
  TOKEN=$(a2acli auth token -u https://eldamo.mithlond.com)`,
		Run: runAuthToken,
	}

	authCmd.AddCommand(loginCmd, statusCmd, logoutCmd, tokenCmd)
	return authCmd
}

// oauthSchemeFromCard extracts the first OAuth2SecurityScheme from an AgentCard.
// Returns nil if none is present.
func oauthSchemeFromCard(card *a2a.AgentCard) *a2a.OAuth2SecurityScheme {
	for _, scheme := range card.SecuritySchemes {
		if s, ok := scheme.(a2a.OAuth2SecurityScheme); ok {
			return &s
		}
	}
	return nil
}

// authURLsFromScheme extracts (authorizationURL, tokenURL) from an OAuth2 scheme.
func authURLsFromScheme(s *a2a.OAuth2SecurityScheme) (authURL, tokenURL string) {
	if s == nil {
		return "", ""
	}
	switch f := s.Flows.(type) {
	case a2a.AuthorizationCodeOAuthFlow:
		return f.AuthorizationURL, f.TokenURL
	case a2a.ClientCredentialsOAuthFlow:
		return "", f.TokenURL
	case a2a.DeviceCodeOAuthFlow:
		return f.DeviceAuthorizationURL, f.TokenURL
	}
	return "", ""
}

// newState generates a random CSRF state token.
func newState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newCLIOAuthManager builds an a2aclient/oauth.Manager backed by a2acli's
// XDG file grant store and CIMD DefaultClientID.
func newCLIOAuthManager() (*sdkoauth.Manager, *oauth.FileGrantStore, error) {
	store, err := oauth.NewFileGrantStore("")
	if err != nil {
		return nil, nil, err
	}
	var regs []sdkoauth.Registration
	if authClientID != "" && authIssuer != "" {
		regs = append(regs, sdkoauth.Registration{
			Authority: authIssuer,
			ClientID:  authClientID,
			Scopes:    normalizeStringList(authScopes),
		})
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	return oauth.NewSDKManager(store, httpClient, regs...), store, nil
}

func runAuthLogin(cmd *cobra.Command, _ []string) {
	ctx := cmd.Context()

	card, cardErr := resolveAgentCard(ctx, serviceURL)
	if cardErr != nil {
		verboseLog("AgentCard fetch failed (%v); attempting RFC 9728 Protected Resource Metadata discovery", cardErr)
	}

	// Non-interactive client credentials flow when --client-secret is supplied.
	if authClientID != "" && authClientSecret != "" {
		scheme := oauthSchemeFromCard(card)
		_, tokenURL := authURLsFromScheme(scheme)
		if tokenURL == "" {
			fatalf("no token URL in OAuth2 scheme", fmt.Errorf("serviceURL=%s", serviceURL),
				"The AgentCard's OAuth2SecurityScheme must include a token endpoint")
		}
		runClientCredentials(ctx, tokenURL)
		return
	}

	// Prefer a2a-go's oauth.Manager for RFC 9728 Protected Resource Metadata
	// discovery, Device Authorization Grant (--device), and standards-based PKCE.
	mgr, _, mgrErr := newCLIOAuthManager()
	if mgrErr == nil {
		req, discErr := discoverOAuthRequirement(ctx, mgr, serviceURL, card)
		if discErr == nil && req != nil {
			if runSDKOAuthSignIn(ctx, mgr, req) {
				return
			}
		} else if discErr != nil {
			verboseLog("oauth.Manager discovery fallback: %v", discErr)
		}
	}

	// Fallback for AgentCards declaring inline-only OAuth2 endpoints without an
	// AS issuer/metadata document (legacy Mithlond CIMD loopback flow).
	if cardErr != nil {
		fatalf("failed to resolve AgentCard", cardErr, "Check --service-url or A2ACLI_SERVICE_URL")
	}
	if authDeviceFlow {
		fatalf("device authorization flow unavailable", fmt.Errorf("no device authorization endpoint discovered for %s", serviceURL),
			"Ensure the server publishes OAuth 2.0 Device Authorization metadata (RFC 8628) or Protected Resource Metadata (RFC 9728)")
	}

	scheme := oauthSchemeFromCard(card)
	if scheme == nil {
		fatalf("no OAuth2 security scheme in AgentCard", fmt.Errorf("serviceURL=%s", serviceURL),
			"Run 'a2acli discover' to inspect the card's security schemes")
	}

	authURL, tokenURL := authURLsFromScheme(scheme)
	if tokenURL == "" {
		fatalf("no token URL in OAuth2 scheme", fmt.Errorf("flows=%T", scheme.Flows),
			"The AgentCard's OAuth2SecurityScheme must include a token endpoint")
	}
	if authURL == "" {
		fatalf("no authorization URL in OAuth2 scheme", fmt.Errorf("flows=%T", scheme.Flows),
			"Use --device for Device Grant or --client-id/--client-secret for client credentials")
	}

	verboseLog("oauth2 (legacy loopback): authURL=%s tokenURL=%s", authURL, tokenURL)
	runLegacyPKCELogin(ctx, authURL, tokenURL)
}

func discoverOAuthRequirement(ctx context.Context, mgr *sdkoauth.Manager, targetURL string, card *a2a.AgentCard) (*sdkoauth.Requirement, error) {
	if card != nil {
		ifaceURL := targetURL
		if len(card.SupportedInterfaces) > 0 && card.SupportedInterfaces[0].URL != "" {
			ifaceURL = card.SupportedInterfaces[0].URL
		}
		if req, err := mgr.Discover(ctx, ifaceURL, card); err == nil && req != nil {
			return req, nil
		}
	}
	return mgr.Discover(ctx, targetURL, nil)
}

func runSDKOAuthSignIn(ctx context.Context, mgr *sdkoauth.Manager, req *sdkoauth.Requirement) bool {
	opts := sdkoauth.SignInOptions{
		Scopes: normalizeStringList(authScopes),
	}
	if authDeviceFlow {
		opts.ShowCode = printDeviceCode
	} else {
		opts.ShowURL = func(authURL string) {
			fmt.Printf("Opening browser for authentication...\n")
			fmt.Printf("If the browser does not open, visit:\n  %s\n\n", authURL)
			if err := oauth.OpenBrowser(authURL); err != nil {
				verboseLog("browser open failed: %v (user must navigate manually)", err)
			}
		}
		opts.ShowCode = printDeviceCode
	}

	signInCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	grant, err := mgr.SignIn(signInCtx, req, opts)
	if err != nil {
		if !authDeviceFlow && errors.Is(err, sdkoauth.ErrNoAuthorizationEndpoint) {
			return false
		}
		fatalf("OAuth sign-in failed", err, "Verify authorization server endpoints or pass --issuer and --client-id")
	}

	fmt.Printf("Authenticated via OAuth (%s). Grant stored for %s\n", grant.Endpoints.Issuer, grant.Resource)
	if !grant.ExpiresAt.IsZero() {
		fmt.Printf("Expires: %s\n", grant.ExpiresAt.Format(time.RFC3339))
	}
	return true
}

func printDeviceCode(dc sdkoauth.DeviceCode) {
	fmt.Printf("Device Authorization Required:\n")
	if dc.VerificationURIComplete != "" {
		fmt.Printf("  Visit: %s\n", dc.VerificationURIComplete)
	} else {
		fmt.Printf("  Visit: %s\n", dc.VerificationURI)
		fmt.Printf("  Code:  %s\n", dc.UserCode)
	}
	if !dc.ExpiresAt.IsZero() {
		fmt.Printf("  Expires: %s\n", dc.ExpiresAt.Format(time.RFC3339))
	}
	fmt.Printf("Waiting for authorization...\n")
}

func runLegacyPKCELogin(ctx context.Context, authURL, tokenURL string) {

	pkce, err := oauth.NewChallenge()
	if err != nil {
		fatalf("failed to generate PKCE challenge", err, "")
	}

	state, err := newState()
	if err != nil {
		fatalf("failed to generate state", err, "")
	}

	// Start callback server — fails immediately if port 8080 is in use (a2ac-38z.2).
	ch, stop, err := oauth.StartCallbackServer(ctx, state)
	if err != nil {
		fatalf("failed to start callback server", err,
			"Free port 8080 and retry. The OAuth callback must listen on "+oauth.RedirectURI)
	}
	defer stop()

	loginURL := oauth.AuthURL(authURL, state, pkce)
	verboseLog("opening browser: %s", loginURL)

	fmt.Printf("Opening browser for authentication...\n")
	fmt.Printf("If the browser does not open, visit:\n  %s\n\n", loginURL)

	if err := oauth.OpenBrowser(loginURL); err != nil {
		verboseLog("browser open failed: %v (user must navigate manually)", err)
	}

	fmt.Printf("Waiting for callback on %s ...\n", oauth.RedirectURI)

	select {
	case result := <-ch:
		if result.Err != nil {
			fatalf("authentication failed", result.Err, "Check the browser for error details")
		}
		verboseLog("received code, exchanging for token")
		tok, err := oauth.ExchangeCode(ctx, tokenURL, result.Code, pkce)
		if err != nil {
			fatalf("token exchange failed", err, "Check the token endpoint or your credentials")
		}
		stored := &oauth.StoredToken{
			AccessToken:  tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			Scope:        tok.Scope,
			TokenURL:     tokenURL,
		}
		if tok.ExpiresIn > 0 {
			stored.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
		}
		if err := oauth.SaveToken(serviceURL, stored); err != nil {
			fatalf("failed to save token", err, "Check ~/.config/a2acli/tokens/ permissions")
		}
		fmt.Printf("Authenticated. Token stored for %s\n", serviceURL)
		if !stored.ExpiresAt.IsZero() {
			fmt.Printf("Expires: %s\n", stored.ExpiresAt.Format(time.RFC3339))
		}

	case <-time.After(5 * time.Minute):
		fatalf("authentication timed out", fmt.Errorf("no callback after 5 minutes"),
			"Restart 'a2acli auth login' and complete the browser flow within 5 minutes")
	}
}

func runClientCredentials(ctx context.Context, _ string) {
	body := fmt.Sprintf("grant_type=client_credentials&client_id=%s&client_secret=%s",
		authClientID, authClientSecret)
	_ = body // exchange via ExchangeCode variant — TODO: implement client_credentials exchange
	fmt.Printf("client credentials flow not yet implemented — use --token $(make token) for now\n")
	_ = ctx
}

func runAuthStatus(cmd *cobra.Command, _ []string) {
	// Check SDK oauth.Manager grant store first.
	if store, err := oauth.NewFileGrantStore(""); err == nil {
		if g, gErr := store.FindByResource(cmd.Context(), serviceURL); gErr == nil && g != nil {
			expired := !g.ExpiresAt.IsZero() && time.Now().After(g.ExpiresAt)
			if disableTUI {
				b, _ := json.MarshalIndent(map[string]any{
					"service_url": serviceURL,
					"source":      "sdk-oauth-manager",
					"issuer":      g.Endpoints.Issuer,
					"has_token":   g.AccessToken != "",
					"expires_at":  g.ExpiresAt,
					"expired":     expired,
					"has_refresh": g.RefreshToken != "",
					"scopes":      g.GrantedScopes,
				}, "", "  ")
				fmt.Println(string(b))
				return
			}
			fmt.Printf("OAuth Grant for %s (issuer: %s):\n", serviceURL, g.Endpoints.Issuer)
			if expired {
				fmt.Printf("  Status:  EXPIRED\n")
			} else if g.ExpiresAt.IsZero() {
				fmt.Printf("  Status:  valid (no expiry)\n")
			} else {
				fmt.Printf("  Status:  valid (expires %s)\n", g.ExpiresAt.Format(time.RFC3339))
			}
			fmt.Printf("  Refresh: %v\n", g.RefreshToken != "")
			return
		}
	}

	tok, err := oauth.LoadToken(serviceURL)
	if err != nil {
		fatalf("failed to load token", err, "")
	}
	if tok == nil {
		fmt.Printf("No token stored for %s\n", serviceURL)
		fmt.Printf("Hint: run 'a2acli auth login --service-url %s'\n", serviceURL)
		return
	}

	if disableTUI {
		b, _ := json.MarshalIndent(map[string]any{
			"service_url": serviceURL,
			"has_token":   tok.AccessToken != "",
			"expires_at":  tok.ExpiresAt,
			"expired":     tok.IsExpired(),
			"has_refresh": tok.RefreshToken != "",
			"scope":       tok.Scope,
		}, "", "  ")
		fmt.Println(string(b))
		return
	}

	fmt.Printf("Token for %s:\n", serviceURL)
	if tok.IsExpired() {
		fmt.Printf("  Status:  EXPIRED\n")
	} else if tok.ExpiresAt.IsZero() {
		fmt.Printf("  Status:  valid (no expiry)\n")
	} else {
		fmt.Printf("  Status:  valid (expires %s)\n", tok.ExpiresAt.Format(time.RFC3339))
	}
	fmt.Printf("  Scope:   %s\n", tok.Scope)
	fmt.Printf("  Refresh: %v\n", tok.RefreshToken != "")
}

func runAuthLogout(cmd *cobra.Command, _ []string) {
	if store, err := oauth.NewFileGrantStore(""); err == nil {
		_ = store.DeleteByResource(cmd.Context(), serviceURL)
	}
	if err := oauth.DeleteToken(serviceURL); err != nil {
		fatalf("failed to delete token", err, "")
	}
	fmt.Printf("Token deleted for %s\n", serviceURL)
}

func runAuthToken(cmd *cobra.Command, _ []string) {
	if store, err := oauth.NewFileGrantStore(""); err == nil {
		if g, gErr := store.FindByResource(cmd.Context(), serviceURL); gErr == nil && g != nil && g.AccessToken != "" {
			if g.ExpiresAt.IsZero() || time.Now().Before(g.ExpiresAt) {
				fmt.Print(g.AccessToken)
				return
			}
		}
	}

	tok, err := oauth.LoadValidToken(cmd.Context(), serviceURL)
	if err != nil {
		fatalf("failed to load token", err, "")
	}
	if tok == nil || tok.AccessToken == "" {
		fatalf("no token stored", fmt.Errorf("serviceURL=%s", serviceURL),
			"Run 'a2acli auth login --service-url "+serviceURL+"'")
	}
	if tok.IsExpired() {
		fatalf("token is expired", fmt.Errorf("expiredAt=%s", tok.ExpiresAt),
			"Run 'a2acli auth login --service-url "+serviceURL+"' to refresh")
	}
	fmt.Print(tok.AccessToken)
}
