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
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acrypto"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/spf13/cobra"
)

var (
	discoverVerifySignature bool
	discoverJWKSURLs        []string
	discoverPublicKeyPath   string
)

// addSignatureFlags registers AgentCard JWS signature verification flags on cmd.
func addSignatureFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&discoverVerifySignature, "verify-signature", false, "Verify AgentCard JWS signatures via a2acrypto (requires --jwks-url or --public-key)")
	cmd.Flags().StringSliceVar(&discoverJWKSURLs, "jwks-url", nil, "Trusted JWKS URL allowlist for AgentCard signature verification (repeatable)")
	cmd.Flags().StringVar(&discoverPublicKeyPath, "public-key", "", "Path to a PEM or JWK/JWKS public key file for AgentCard signature verification")
}

// addDiscoverFlags registers the flag set shared by flat `discover` and `card get`.
func addDiscoverFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&discoverExtended, "extended", false, "Fetch the authenticated extended AgentCard")
	addSignatureFlags(cmd)
}

// signatureInfo holds decoded metadata from an AgentCardSignature protected header.
type signatureInfo struct {
	Alg string `json:"alg,omitempty"`
	Kid string `json:"kid,omitempty"`
	JKU string `json:"jku,omitempty"`
}

// signatureCheckResult captures the verification outcome for one AgentCard signature.
type signatureCheckResult struct {
	Index int    `json:"index"`
	Alg   string `json:"alg,omitempty"`
	Kid   string `json:"kid,omitempty"`
	JKU   string `json:"jku,omitempty"`
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
}

// decodeProtectedHeader extracts alg, kid, and jku from a base64url JWS protected header.
func decodeProtectedHeader(protected string) signatureInfo {
	decoded, err := base64.RawURLEncoding.DecodeString(protected)
	if err != nil {
		return signatureInfo{}
	}
	var hdr map[string]any
	if err := json.Unmarshal(decoded, &hdr); err != nil {
		return signatureInfo{}
	}
	alg, _ := hdr["alg"].(string)
	kid, _ := hdr["kid"].(string)
	jku, _ := hdr["jku"].(string)
	return signatureInfo{Alg: alg, Kid: kid, JKU: jku}
}

// inspectSignatures returns decoded metadata for every signature on card.
func inspectSignatures(card *a2a.AgentCard) []signatureInfo {
	if card == nil || len(card.Signatures) == 0 {
		return nil
	}
	infos := make([]signatureInfo, 0, len(card.Signatures))
	for _, sig := range card.Signatures {
		infos = append(infos, decodeProtectedHeader(sig.Protected))
	}
	return infos
}

// resolveCardFetchURL mirrors agentcard.Resolver's well-known path convention:
// root URLs (empty path or "/") append /.well-known/agent-card.json; explicit
// non-root paths are fetched directly.
func resolveCardFetchURL(targetURL string) (string, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return "", fmt.Errorf("invalid agent card URL %q: %w", targetURL, err)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = a2asrv.WellKnownAgentCardPath
	}
	return u.String(), nil
}

// fetchRawAgentCard retrieves the exact AgentCard JSON bytes from targetURL so
// RFC 8785 canonicalization during JWS verification operates on the wire bytes
// the server actually signed (not a re-marshaled Go struct).
func fetchRawAgentCard(ctx context.Context, targetURL string) (json.RawMessage, error) {
	fetchURL, err := resolveCardFetchURL(targetURL)
	if err != nil {
		return nil, err
	}

	t := requestTimeout
	if t == 0 {
		t = 15 * time.Second
	}
	httpClient := &http.Client{Timeout: t}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	} else if authToken != "" {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	for _, h := range authHeaders {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) == 2 {
			req.Header.Add(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]))
		} else if len(parts) == 1 && strings.HasPrefix(strings.ToLower(parts[0]), "bearer ") {
			req.Header.Add("Authorization", strings.TrimSpace(parts[0]))
		}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent card request %q returned HTTP %d", fetchURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

// cliKeyResolver resolves keys from verifier-trusted sources only: an optional
// local public-key file and/or an explicit JWKS URL allowlist. Signer-supplied
// jku headers are never fetched unless they appear on the allowlist.
type cliKeyResolver struct {
	localResolver a2acrypto.KeyResolver
	jwksResolver  *a2acrypto.JWKSKeyResolver
	jwksAllowlist []string
}

func (r *cliKeyResolver) ResolveKey(ctx context.Context, kid, untrustedJKU string) (crypto.PublicKey, error) {
	if r.localResolver != nil {
		if key, err := r.localResolver.ResolveKey(ctx, kid, untrustedJKU); err == nil {
			return key, nil
		}
	}
	if r.jwksResolver != nil {
		if untrustedJKU != "" {
			return r.jwksResolver.ResolveKey(ctx, kid, untrustedJKU)
		}
		// When the signature header omits jku, query each explicitly trusted
		// --jwks-url allowlist entry by kid.
		var lastErr error
		for _, trustedURL := range r.jwksAllowlist {
			key, err := r.jwksResolver.ResolveKey(ctx, kid, trustedURL)
			if err == nil {
				return key, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("no trusted key resolved for kid %q", kid)
}

func buildKeyResolver(jwksURLs []string, publicKeyPath string) (a2acrypto.KeyResolver, error) {
	cleanURLs := normalizeStringList(jwksURLs)
	if len(cleanURLs) == 0 && strings.TrimSpace(publicKeyPath) == "" {
		return nil, fmt.Errorf("--verify-signature requires a trust root: pass --jwks-url <url> or --public-key <file>")
	}

	res := &cliKeyResolver{jwksAllowlist: cleanURLs}
	if strings.TrimSpace(publicKeyPath) != "" {
		local, err := loadPublicKeyFile(publicKeyPath)
		if err != nil {
			return nil, fmt.Errorf("loading --public-key %q: %w", publicKeyPath, err)
		}
		res.localResolver = local
	}
	if len(cleanURLs) > 0 {
		t := requestTimeout
		if t == 0 {
			t = 15 * time.Second
		}
		res.jwksResolver = a2acrypto.NewJWKSKeyResolver(&http.Client{Timeout: t}, cleanURLs)
	}
	return res, nil
}

// loadPublicKeyFile loads either a PEM public key/certificate or a JSON JWK/JWKS file.
func loadPublicKeyFile(path string) (a2acrypto.KeyResolver, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "{") {
		return parseJWKOrJWKS([]byte(trimmed))
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("file is neither valid PEM nor JSON JWK/JWKS")
	}

	var pub crypto.PublicKey
	switch block.Type {
	case "PUBLIC KEY":
		pub, err = x509.ParsePKIXPublicKey(block.Bytes)
	case "RSA PUBLIC KEY":
		pub, err = x509.ParsePKCS1PublicKey(block.Bytes)
	case "CERTIFICATE":
		var cert *x509.Certificate
		cert, err = x509.ParseCertificate(block.Bytes)
		if err == nil {
			pub = cert.PublicKey
		}
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, err
	}
	return a2acrypto.KeyResolverFunc(func(_ context.Context, _ string) (crypto.PublicKey, error) {
		return pub, nil
	}), nil
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func parseJWKOrJWKS(data []byte) (a2acrypto.KeyResolver, error) {
	var set struct {
		Keys []jwkEntry `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err == nil && len(set.Keys) > 0 {
		byKid := make(map[string]crypto.PublicKey, len(set.Keys))
		var single crypto.PublicKey
		for _, entry := range set.Keys {
			pub, err := entry.toPublicKey()
			if err != nil {
				continue
			}
			if entry.Kid != "" {
				byKid[entry.Kid] = pub
			}
			if single == nil {
				single = pub
			}
		}
		if len(byKid) == 0 && single == nil {
			return nil, fmt.Errorf("JWKS file contained no supported public keys")
		}
		return a2acrypto.KeyResolverFunc(func(_ context.Context, kid string) (crypto.PublicKey, error) {
			if k, ok := byKid[kid]; ok {
				return k, nil
			}
			if len(byKid) == 0 && single != nil {
				return single, nil
			}
			return nil, fmt.Errorf("kid %q not found in local JWKS", kid)
		}), nil
	}

	var singleJWK jwkEntry
	if err := json.Unmarshal(data, &singleJWK); err != nil {
		return nil, fmt.Errorf("invalid JWK/JWKS JSON: %w", err)
	}
	pub, err := singleJWK.toPublicKey()
	if err != nil {
		return nil, err
	}
	return a2acrypto.KeyResolverFunc(func(_ context.Context, kid string) (crypto.PublicKey, error) {
		if singleJWK.Kid != "" && kid != singleJWK.Kid {
			return nil, fmt.Errorf("kid %q does not match key %q", kid, singleJWK.Kid)
		}
		return pub, nil
	}), nil
}

func (k jwkEntry) toPublicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported OKP curve %q", k.Crv)
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid Ed25519 JWK x coordinate")
		}
		return ed25519.PublicKey(x), nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, fmt.Errorf("invalid EC x: %w", err)
		}
		yb, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, fmt.Errorf("invalid EC y: %w", err)
		}
		x := new(big.Int).SetBytes(xb)
		y := new(big.Int).SetBytes(yb)
		bits := curve.Params().BitSize
		if x.BitLen() > bits || y.BitLen() > bits {
			return nil, fmt.Errorf("EC coordinate out of range for %s", k.Crv)
		}
		size := (bits + 7) / 8
		point := make([]byte, 1+2*size)
		point[0] = 4
		x.FillBytes(point[1 : 1+size])
		y.FillBytes(point[1+size:])
		pub, err := ecdsa.ParseUncompressedPublicKey(curve, point)
		if err != nil {
			return nil, fmt.Errorf("invalid EC public key: %w", err)
		}
		return pub, nil
	case "RSA":
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, fmt.Errorf("invalid RSA n: %w", err)
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, fmt.Errorf("invalid RSA e: %w", err)
		}
		e := new(big.Int).SetBytes(eb)
		if e.BitLen() == 0 || e.BitLen() > 32 {
			return nil, fmt.Errorf("invalid RSA exponent")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(e.Int64())}, nil
	default:
		return nil, fmt.Errorf("unsupported JWK key type %q", k.Kty)
	}
}

// verifyAgentCardSignatures checks every signature on card against raw JSON bytes
// using a2acrypto.Verifier. Returns an error if the card is unsigned or any
// signature fails verification.
func verifyAgentCardSignatures(ctx context.Context, raw json.RawMessage, card *a2a.AgentCard, jwksURLs []string, publicKeyPath string) ([]signatureCheckResult, error) {
	if card == nil || len(card.Signatures) == 0 {
		return nil, fmt.Errorf("AgentCard has no signatures to verify")
	}
	kr, err := buildKeyResolver(jwksURLs, publicKeyPath)
	if err != nil {
		return nil, err
	}
	verifier := a2acrypto.NewVerifier(a2acrypto.VerifierConfig{KeyResolver: kr})

	results := make([]signatureCheckResult, 0, len(card.Signatures))
	var failures []string
	for i := range card.Signatures {
		sig := card.Signatures[i]
		hdr := decodeProtectedHeader(sig.Protected)
		res := signatureCheckResult{
			Index: i,
			Alg:   hdr.Alg,
			Kid:   hdr.Kid,
			JKU:   hdr.JKU,
		}
		if err := verifier.Verify(ctx, raw, &sig); err != nil {
			res.Valid = false
			res.Error = err.Error()
			failures = append(failures, fmt.Sprintf("signature[%d] (kid=%q alg=%q): %v", i, hdr.Kid, hdr.Alg, err))
		} else {
			res.Valid = true
		}
		results = append(results, res)
	}
	if len(failures) > 0 {
		return results, fmt.Errorf("signature verification failed: %s", strings.Join(failures, "; "))
	}
	return results, nil
}

func printCardSignatures(card *a2a.AgentCard) {
	infos := inspectSignatures(card)
	if len(infos) == 0 {
		return
	}
	parts := make([]string, 0, len(infos))
	for _, info := range infos {
		var meta []string
		if info.Alg != "" {
			meta = append(meta, "alg="+info.Alg)
		}
		if info.Kid != "" {
			meta = append(meta, "kid="+info.Kid)
		}
		if len(meta) == 0 {
			parts = append(parts, "unparsed")
		} else {
			parts = append(parts, strings.Join(meta, " "))
		}
	}
	fmt.Printf("%s %d (%s)\n", StyleMuted.Render("Signatures:"), len(infos), strings.Join(parts, "; "))
}

func printSignatureVerification(results []signatureCheckResult) {
	for _, r := range results {
		status := StylePass.Render("VERIFIED")
		if !r.Valid {
			status = StyleFail.Render("FAILED")
		}
		fmt.Printf("  Signature[%d]: [%s] alg=%s kid=%s", r.Index, status, r.Alg, r.Kid)
		if r.Error != "" {
			fmt.Printf(" (%s)", r.Error)
		}
		fmt.Println()
	}
}

// normalizeStringList trims whitespace, splits comma-separated entries, and
// deduplicates non-empty values while preserving order.
func normalizeStringList(items []string) []string {
	var out []string
	for _, raw := range items {
		for _, part := range strings.Split(raw, ",") {
			v := strings.TrimSpace(part)
			if v == "" || slices.Contains(out, v) {
				continue
			}
			out = append(out, v)
		}
	}
	return out
}
