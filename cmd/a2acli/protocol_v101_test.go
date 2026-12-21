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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acrypto"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
)

func TestCardWithTenantOverride(t *testing.T) {
	orig := &a2a.AgentCard{
		Name: "MultiTenant Agent",
		SupportedInterfaces: []*a2a.AgentInterface{
			{URL: "http://example.com", ProtocolBinding: a2a.TransportProtocolJSONRPC, Tenant: "card-tenant"},
		},
	}

	if got := interfaceTenants(orig); !slices.Equal(got, []string{"card-tenant"}) {
		t.Errorf("interfaceTenants(orig) = %v, want [card-tenant]", got)
	}

	// Empty override returns original card unchanged.
	unchanged := cardWithTenantOverride(orig, "")
	if unchanged != orig {
		t.Errorf("cardWithTenantOverride(orig, \"\") returned copy, want original pointer")
	}

	// Non-empty override clones interfaces without mutating original.
	overridden := cardWithTenantOverride(orig, "cli-tenant")
	if got := overridden.SupportedInterfaces[0].Tenant; got != "cli-tenant" {
		t.Errorf("overridden Tenant = %q, want %q", got, "cli-tenant")
	}
	if got := orig.SupportedInterfaces[0].Tenant; got != "card-tenant" {
		t.Errorf("original card was mutated: Tenant = %q, want %q", got, "card-tenant")
	}
}

func TestWithTenantContext(t *testing.T) {
	orig := tenantID
	t.Cleanup(func() { tenantID = orig })

	tenantID = ""
	if got, ok := a2a.TenantFrom(withTenantContext(t.Context())); ok || got != "" {
		t.Errorf("withTenantContext(\"\") attached tenant %q (ok=%v), want none", got, ok)
	}

	tenantID = "acme-west"
	if got, ok := a2a.TenantFrom(withTenantContext(t.Context())); !ok || got != "acme-west" {
		t.Errorf("withTenantContext(\"acme-west\") = (%q, %v), want (\"acme-west\", true)", got, ok)
	}
}

func TestParseMetadataFlags(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		want    map[string]any
		wantErr bool
	}{
		{
			name:    "empty",
			entries: nil,
			want:    nil,
		},
		{
			name:    "key_value_and_json_merged",
			entries: []string{"reason=user-cancel", `{"priority":2,"source":"cli"}`},
			want:    map[string]any{"reason": "user-cancel", "priority": float64(2), "source": "cli"},
		},
		{
			name:    "missing_equals",
			entries: []string{"justkey"},
			wantErr: true,
		},
		{
			name:    "invalid_json",
			entries: []string{"{bad json"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMetadataFlags(tc.entries)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseMetadataFlags(%v) = (%v, nil), want error", tc.entries, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseMetadataFlags(%v) unexpected error: %v", tc.entries, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("parseMetadataFlags(%v) = %v, want %v", tc.entries, got, tc.want)
			}
			for k, wv := range tc.want {
				if got[k] != wv {
					t.Errorf("parseMetadataFlags(%v)[%q] = %#v, want %#v", tc.entries, k, got[k], wv)
				}
			}
		})
	}
}

func TestBuildSendConfig_AcceptModes(t *testing.T) {
	orig := acceptModes
	t.Cleanup(func() { acceptModes = orig })

	acceptModes = []string{"text/plain, application/json", "text/plain", "image/png"}
	cfg := buildSendConfig(false)
	want := []string{"text/plain", "application/json", "image/png"}
	if !slices.Equal(cfg.AcceptedOutputModes, want) {
		t.Errorf("buildSendConfig(false).AcceptedOutputModes = %v, want %v", cfg.AcceptedOutputModes, want)
	}
}

func TestBuildMessage_StructuredInput(t *testing.T) {
	origArg, origID := structuredInputArg, structuredInputID
	t.Cleanup(func() {
		structuredInputArg = origArg
		structuredInputID = origID
	})

	payloadFile := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(payloadFile, []byte(`{"email":"alice@example.com","count":3}`), 0600); err != nil {
		t.Fatalf("write temp payload: %v", err)
	}

	structuredInputArg = "@" + payloadFile
	structuredInputID = "req-99"

	if !hasMultimodalInput() {
		t.Fatalf("hasMultimodalInput() = false when --structured-input is set, want true")
	}

	msg, err := buildMessage("")
	if err != nil {
		t.Fatalf("buildMessage(\"\") unexpected error: %v", err)
	}
	if !slices.Contains(msg.Extensions, structuredinput.URI) {
		t.Errorf("msg.Extensions = %v, want to contain %q", msg.Extensions, structuredinput.URI)
	}
	if len(msg.Parts) != 1 {
		t.Fatalf("len(msg.Parts) = %d, want 1", len(msg.Parts))
	}
	meta, ok := structuredinput.GetPartMetadata(msg.Parts[0])
	if !ok {
		t.Fatalf("structuredinput.GetPartMetadata returned ok=false")
	}
	if meta.Type != structuredinput.PartTypeStructuredInput || meta.ID != "req-99" {
		t.Errorf("structuredinput metadata = %+v, want type=%q id=%q", meta, structuredinput.PartTypeStructuredInput, "req-99")
	}
}

func TestVerifyAgentCardSignatures(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	const kid = "test-ec-key-1"
	jwksBody, err := marshalECJWKS(kid, &priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksBody)
	}))
	defer jwksSrv.Close()

	baseCard := &a2a.AgentCard{
		Name:    "Signed Agent",
		Version: "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface("http://127.0.0.1:9001", a2a.TransportProtocolJSONRPC),
		},
	}
	unsignedJSON, err := json.Marshal(baseCard)
	if err != nil {
		t.Fatalf("marshal unsigned card: %v", err)
	}

	signer, err := a2acrypto.NewSigner(a2acrypto.SignerConfig{
		PrivateKey: priv,
		KeyID:      kid,
		JWKSURL:    jwksSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	sig, err := signer.Sign(t.Context(), unsignedJSON)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	baseCard.Signatures = []a2a.AgentCardSignature{*sig}
	signedJSON, err := json.Marshal(baseCard)
	if err != nil {
		t.Fatalf("marshal signed card: %v", err)
	}

	// inspectSignatures decodes alg/kid/jku cleanly.
	infos := inspectSignatures(baseCard)
	if len(infos) != 1 || infos[0].Alg != "ES256" || infos[0].Kid != kid || infos[0].JKU != jwksSrv.URL {
		t.Fatalf("inspectSignatures = %+v, want alg=ES256 kid=%q jku=%q", infos, kid, jwksSrv.URL)
	}

	// 1. Verify via trusted JWKS URL allowlist.
	res, err := verifyAgentCardSignatures(t.Context(), signedJSON, baseCard, []string{jwksSrv.URL}, "")
	if err != nil || len(res) != 1 || !res[0].Valid {
		t.Fatalf("verify via JWKS URL = (%+v, %v), want valid", res, err)
	}

	// 2. Verify via PEM public key file.
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal PKIX: %v", err)
	}
	pemPath := filepath.Join(t.TempDir(), "pub.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0600); err != nil {
		t.Fatalf("write PEM: %v", err)
	}
	if _, err := verifyAgentCardSignatures(t.Context(), signedJSON, baseCard, nil, pemPath); err != nil {
		t.Fatalf("verify via PEM file failed: %v", err)
	}

	// 3. Verify via local JWKS JSON file.
	jwksPath := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(jwksPath, jwksBody, 0600); err != nil {
		t.Fatalf("write JWKS file: %v", err)
	}
	if _, err := verifyAgentCardSignatures(t.Context(), signedJSON, baseCard, nil, jwksPath); err != nil {
		t.Fatalf("verify via local JWKS file failed: %v", err)
	}

	// 4. Reject unlisted jku (anti-SSRF allowlist).
	if _, err := verifyAgentCardSignatures(t.Context(), signedJSON, baseCard, []string{"https://other.example.com/jwks.json"}, ""); err == nil {
		t.Errorf("verify with non-matching JWKS allowlist succeeded, want error")
	}

	// 5. Reject tampered card payload.
	tampered := strings.Replace(string(signedJSON), "Signed Agent", "Evil Agent", 1)
	if _, err := verifyAgentCardSignatures(t.Context(), json.RawMessage(tampered), baseCard, []string{jwksSrv.URL}, ""); err == nil {
		t.Errorf("verify with tampered card succeeded, want error")
	}

	// 6. Reject missing trust root.
	if _, err := verifyAgentCardSignatures(t.Context(), signedJSON, baseCard, nil, ""); err == nil {
		t.Errorf("verify with no trust root succeeded, want error")
	}
}

func marshalECJWKS(kid string, pub *ecdsa.PublicKey) ([]byte, error) {
	raw, err := pub.Bytes()
	if err != nil {
		return nil, err
	}
	coordLen := (len(raw) - 1) / 2
	xBuf := raw[1 : 1+coordLen]
	yBuf := raw[1+coordLen:]
	return json.Marshal(map[string]any{
		"keys": []map[string]any{
			{
				"kty": "EC",
				"crv": "P-256",
				"kid": kid,
				"x":   base64.RawURLEncoding.EncodeToString(xBuf),
				"y":   base64.RawURLEncoding.EncodeToString(yBuf),
			},
		},
	})
}
