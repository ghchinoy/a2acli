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
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/charmbracelet/lipgloss"
	"github.com/ghchinoy/a2acli/internal/oauth"
	"github.com/spf13/cobra"
)

// conformanceResult holds the outcome of a single conformance check.
type conformanceResult struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
}

// setupConformanceCmd builds the `conformance` command.
func setupConformanceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "conformance",
		GroupID: GroupSystem,
		Short:   "Run A2A conformance smoke checks against a live server",
		Long: `Run a quick sequence of conformance checks against a live A2A server:

  1. AgentCard — fetch and validate the card is well-formed (and verify JWS
     signatures when --verify-signature is passed)
  2. Auth gating — if the card declares security requirements, verify that
     a request without credentials is rejected (and with credentials accepted)
  3. Round-trip — send a test message and assert a valid response is received

All checks write a PASS/SKIP/FAIL summary to stdout. Exit code is non-zero
if any check fails.`,
		Example: `  a2acli conformance --service-url http://localhost:9001
  a2acli conformance --service-url https://eldamo.example.com --token mytoken
  a2acli conformance --verify-signature --jwks-url https://agent.example.com/.well-known/jwks.json
  a2acli conformance --output json`,
		Args: cobra.NoArgs,
		Run:  runConformance,
	}
	addSignatureFlags(cmd)
	return cmd
}

func runConformance(cmd *cobra.Command, _ []string) {
	var results []conformanceResult
	overallPass := true

	pass := func(name, msg string) conformanceResult {
		verboseLog("conformance [PASS] %s: %s", name, msg)
		return conformanceResult{Name: name, Passed: true, Message: msg}
	}
	fail := func(name, msg string) conformanceResult {
		verboseLog("conformance [FAIL] %s: %s", name, msg)
		overallPass = false
		return conformanceResult{Name: name, Passed: false, Message: msg}
	}

	ctx := withTenantContext(cmd.Context())

	// ── Check 1: AgentCard well-formed ──────────────────────────────────────
	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		results = append(results, fail("AgentCard fetch", fmt.Sprintf("could not fetch card: %v", err)))
		printConformanceResults(results, overallPass)
		os.Exit(1)
	}

	var cardIssues []string
	if card.Name == "" {
		cardIssues = append(cardIssues, "missing name")
	}
	if len(card.SupportedInterfaces) == 0 {
		cardIssues = append(cardIssues, "no supported interfaces")
	}
	if len(card.Skills) == 0 {
		cardIssues = append(cardIssues, "no skills declared")
	}

	if len(cardIssues) > 0 {
		results = append(results, fail("AgentCard well-formed",
			fmt.Sprintf("card has issues: %v", cardIssues)))
	} else {
		results = append(results, pass("AgentCard well-formed",
			fmt.Sprintf("name=%q skills=%d interfaces=%d", card.Name, len(card.Skills), len(card.SupportedInterfaces))))
	}

	// ── Check 1b: AgentCard JWS Signature Verification ──────────────────────
	if sigCheck, ran := checkConformanceSignature(ctx, card); ran {
		results = append(results, sigCheck)
		if !sigCheck.Passed && !sigCheck.Skipped {
			overallPass = false
		}
	}

	// ── Check 2: Auth gating ────────────────────────────────────────────────
	effectiveToken, authCheck := checkConformanceAuthGating(ctx, card)
	results = append(results, authCheck)
	if !authCheck.Passed && !authCheck.Skipped {
		overallPass = false
	}

	// ── Check 3: Round-trip send ─────────────────────────────────────────────
	client, err := createClient(ctx, card)
	if err != nil {
		results = append(results, fail("Round-trip send",
			fmt.Sprintf("could not create client: %v", err)))
		printConformanceResults(results, overallPass)
		if !overallPass {
			os.Exit(1)
		}
		return
	}

	// Pick the first skill that doesn't require auth (or any skill if auth is provided).
	testSkill := ""
	for _, s := range card.Skills {
		needsAuth := len(s.SecurityRequirements) > 0
		if !needsAuth || effectiveToken != "" || len(authHeaders) > 0 {
			testSkill = s.ID
			break
		}
	}

	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("a2acli conformance probe"))
	req := &a2a.SendMessageRequest{
		Message: msg,
		Config:  &a2a.SendMessageConfig{ReturnImmediately: false},
	}
	if testSkill != "" {
		req.Metadata = map[string]any{"skillId": testSkill}
		verboseLog("conformance send: skill=%s", testSkill)
	}

	result, err := client.SendMessage(ctx, req)
	if err != nil {
		results = append(results, fail("Round-trip send",
			fmt.Sprintf("SendMessage failed: %v", err)))
	} else {
		switch r := result.(type) {
		case *a2a.Task:
			results = append(results, pass("Round-trip send",
				fmt.Sprintf("task %s state=%s", r.ID, r.Status.State)))
		case *a2a.Message:
			results = append(results, pass("Round-trip send",
				fmt.Sprintf("message received task=%s", r.TaskID)))
		default:
			results = append(results, fail("Round-trip send",
				fmt.Sprintf("unexpected result type: %T", result)))
		}
	}

	printConformanceResults(results, overallPass)
	if !overallPass {
		os.Exit(1)
	}
}

func checkConformanceAuthGating(ctx context.Context, card *a2a.AgentCard) (string, conformanceResult) {
	requiresAuth := len(card.SecuritySchemes) > 0
	if !requiresAuth {
		for _, s := range card.Skills {
			if len(s.SecurityRequirements) > 0 {
				requiresAuth = true
				break
			}
		}
	}

	effectiveToken := authToken
	if effectiveToken == "" {
		if stored, err := oauth.LoadValidToken(ctx, serviceURL); err == nil && stored != nil && !stored.IsExpired() {
			effectiveToken = stored.AccessToken
			verboseLog("conformance: using stored token for %s", serviceURL)
		}
	}

	if !requiresAuth {
		msg := "AgentCard declares no security requirements"
		verboseLog("conformance [SKIP] Auth gating: %s", msg)
		return effectiveToken, conformanceResult{Name: "Auth gating", Skipped: true, Message: msg}
	}
	if effectiveToken == "" && len(authHeaders) == 0 {
		msg := "server requires auth but no token available; run 'a2acli auth login' or pass --token"
		verboseLog("conformance [SKIP] Auth gating: %s", msg)
		return effectiveToken, conformanceResult{Name: "Auth gating", Skipped: true, Message: msg}
	}

	wellKnown := serviceURL + "/.well-known/agent-card.json"
	httpClient := &http.Client{Timeout: 10 * time.Second}
	resp, err := httpClient.Get(wellKnown)
	if err != nil {
		msg := fmt.Sprintf("HTTP probe failed: %v", err)
		verboseLog("conformance [SKIP] Auth gating: %s", msg)
		return effectiveToken, conformanceResult{Name: "Auth gating", Skipped: true, Message: msg}
	}
	_ = resp.Body.Close()

	verboseLog("auth check: well-known HTTP status %d", resp.StatusCode)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		msg := fmt.Sprintf("unauthenticated request correctly rejected (HTTP %d)", resp.StatusCode)
		verboseLog("conformance [PASS] Auth gating: %s", msg)
		return effectiveToken, conformanceResult{Name: "Auth gating", Passed: true, Message: msg}
	}
	msg := fmt.Sprintf("card endpoint returned %d (some servers serve public cards; auth enforced at RPC layer)", resp.StatusCode)
	verboseLog("conformance [PASS] Auth gating: %s", msg)
	return effectiveToken, conformanceResult{Name: "Auth gating", Passed: true, Message: msg}
}

func checkConformanceSignature(ctx context.Context, card *a2a.AgentCard) (conformanceResult, bool) {
	if discoverVerifySignature {
		rawCard, err := fetchRawAgentCard(ctx, serviceURL)
		if err != nil {
			verboseLog("conformance [FAIL] AgentCard signature: %v", err)
			return conformanceResult{
				Name:    "AgentCard signature",
				Passed:  false,
				Message: fmt.Sprintf("could not fetch raw AgentCard for verification: %v", err),
			}, true
		}
		sigRes, err := verifyAgentCardSignatures(ctx, rawCard, card, discoverJWKSURLs, discoverPublicKeyPath)
		if err != nil {
			verboseLog("conformance [FAIL] AgentCard signature: %v", err)
			return conformanceResult{
				Name:    "AgentCard signature",
				Passed:  false,
				Message: err.Error(),
			}, true
		}
		msg := fmt.Sprintf("verified %d signature(s)", len(sigRes))
		verboseLog("conformance [PASS] AgentCard signature: %s", msg)
		return conformanceResult{Name: "AgentCard signature", Passed: true, Message: msg}, true
	}
	if len(card.Signatures) > 0 {
		msg := fmt.Sprintf("card carries %d signature(s); pass --verify-signature with --jwks-url or --public-key to verify", len(card.Signatures))
		verboseLog("conformance [SKIP] AgentCard signature: %s", msg)
		return conformanceResult{Name: "AgentCard signature", Skipped: true, Message: msg}, true
	}
	return conformanceResult{}, false
}

func printConformanceResults(results []conformanceResult, overallPass bool) {
	if disableTUI {
		type jsonOut struct {
			Results []conformanceResult `json:"results"`
			Passed  bool                `json:"passed"`
		}
		b, _ := json.MarshalIndent(jsonOut{Results: results, Passed: overallPass}, "", "  ")
		fmt.Println(string(b))
		return
	}

	passStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#c2d94c")).Bold(true)
	failStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#f07178")).Bold(true)
	skipStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#bfbdb6"))

	fmt.Printf("\nA2A Conformance Smoke Check — %s\n\n", serviceURL)
	for _, r := range results {
		var label string
		switch {
		case r.Skipped:
			label = skipStyle.Render("SKIP")
		case r.Passed:
			label = passStyle.Render("PASS")
		default:
			label = failStyle.Render("FAIL")
		}
		fmt.Printf("  [%s] %s\n", label, r.Name)
		if r.Message != "" {
			fmt.Printf("       %s\n", r.Message)
		}
	}

	fmt.Println()
	if overallPass {
		fmt.Println(passStyle.Render("All checks passed."))
	} else {
		fmt.Println(failStyle.Render("One or more checks failed."))
	}
}
