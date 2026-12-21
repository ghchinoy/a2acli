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

package e2e_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"iter"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acrypto"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/jsonschema-go/jsonschema"
	"google.golang.org/grpc"
)

func buildV101CLI(t *testing.T) (string, func(env []string, args ...string) (string, error)) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "a2acli")
	build := exec.Command("go", "build", "-o", bin, "../cmd/a2acli")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2acli: %v\nOutput:\n%s", err, out)
	}
	cacheDir := t.TempDir()
	runCLI := func(env []string, args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(),
			"GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore",
			"XDG_CACHE_HOME="+cacheDir,
		)
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	return bin, runCLI
}

// ── 1. Multi-Tenancy (a2ac-zur) ──────────────────────────────────────────────

type tenantCaptureInterceptor struct {
	a2asrv.PassthroughCallInterceptor
	mu         sync.Mutex
	lastTenant string
	cancelMeta map[string]any
}

func (c *tenantCaptureInterceptor) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := a2a.TenantFrom(ctx); ok && t != "" {
		c.lastTenant = t
	}
	switch p := req.Payload.(type) {
	case *a2a.SendMessageRequest:
		if p.Tenant != "" {
			c.lastTenant = p.Tenant
		}
	case *a2a.CancelTaskRequest:
		if p.Tenant != "" {
			c.lastTenant = p.Tenant
		}
		c.cancelMeta = p.Metadata
	}
	return ctx, nil, nil
}

func (c *tenantCaptureInterceptor) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastTenant = ""
	c.cancelMeta = nil
}

func (c *tenantCaptureInterceptor) tenant() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastTenant
}

func (c *tenantCaptureInterceptor) metadata() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelMeta
}

type inspectableExecutor struct {
	mu          sync.Mutex
	acceptModes []string
	parkTask    bool
}

func (e *inspectableExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	e.mu.Lock()
	e.acceptModes = slices.Clone(execCtx.AcceptedOutputModes)
	park := e.parkTask
	e.mu.Unlock()

	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if park {
			_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired,
				a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart("waiting"))), nil)
			return
		}
		_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted,
			a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart("ok"))), nil)
	}
}

func (e *inspectableExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func TestMultiTenancyOnTheWire(t *testing.T) {
	_, runCLI := buildV101CLI(t)

	interceptor := &tenantCaptureInterceptor{}
	execImpl := &inspectableExecutor{}
	handler := a2asrv.NewHandler(execImpl, a2asrv.WithCallInterceptors(interceptor))

	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("http listen: %v", err)
	}
	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("grpc listen: %v", err)
	}

	httpBase := "http://" + httpLn.Addr().String()
	grpcAddr := grpcLn.Addr().String()

	jsonrpcIface := a2a.NewAgentInterface(httpBase+"/jsonrpc", a2a.TransportProtocolJSONRPC)
	jsonrpcIface.Tenant = "card-default-tenant"
	restIface := a2a.NewAgentInterface(httpBase+"/rest", a2a.TransportProtocolHTTPJSON)
	restIface.Tenant = "card-default-tenant"
	grpcIface := a2a.NewAgentInterface(grpcAddr, a2a.TransportProtocolGRPC)
	grpcIface.Tenant = "card-default-tenant"

	card := &a2a.AgentCard{
		Name:                "Multi-Tenant Test Agent",
		Version:             "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{jsonrpcIface, restIface, grpcIface},
		Skills:              []a2a.AgentSkill{{ID: "echo", Name: "Echo"}},
	}

	mux := http.NewServeMux()
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/jsonrpc", a2asrv.NewJSONRPCHandler(handler))
	mux.Handle("/rest/", http.StripPrefix("/rest", a2asrv.NewRESTHandler(handler)))

	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(httpLn) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	grpcSrv := grpc.NewServer()
	a2agrpc.NewHandler(handler).RegisterWith(grpcSrv)
	go func() { _ = grpcSrv.Serve(grpcLn) }()
	t.Cleanup(func() { grpcSrv.Stop() })

	t.Run("DiscoverShowsTenants", func(t *testing.T) {
		out, err := runCLI(nil, "discover", "-o", "text", "-u", httpBase)
		if err != nil {
			t.Fatalf("discover failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Tenants: card-default-tenant") {
			t.Errorf("discover output missing Tenants line:\n%s", out)
		}
	})

	t.Run("CardTenantAutoPropagatesJSONRPC", func(t *testing.T) {
		interceptor.reset()
		out, err := runCLI(nil, "send", "hello", "-o", "json", "-u", httpBase, "--transport", "jsonrpc")
		if err != nil {
			t.Fatalf("send jsonrpc failed: %v\n%s", err, out)
		}
		if got := interceptor.tenant(); got != "card-default-tenant" {
			t.Errorf("server received tenant %q, want %q", got, "card-default-tenant")
		}
	})

	t.Run("FlagOverridesTenantOverRESTEscaped", func(t *testing.T) {
		interceptor.reset()
		out, err := runCLI(nil, "send", "hello", "-o", "json", "-u", httpBase, "--transport", "rest", "--tenant", "acme/team-1")
		if err != nil {
			t.Fatalf("send rest --tenant failed: %v\n%s", err, out)
		}
		if got := interceptor.tenant(); got != "acme/team-1" {
			t.Errorf("REST server received tenant %q, want %q", got, "acme/team-1")
		}
	})

	t.Run("EnvTenantPropagatesOverGRPC", func(t *testing.T) {
		interceptor.reset()
		out, err := runCLI([]string{"A2ACLI_TENANT=grpc-tenant-42"}, "send", "hello", "-o", "json", "-u", httpBase, "--transport", "grpc")
		if err != nil {
			t.Fatalf("send grpc A2ACLI_TENANT failed: %v\n%s", err, out)
		}
		if got := interceptor.tenant(); got != "grpc-tenant-42" {
			t.Errorf("gRPC server received tenant %q, want %q", got, "grpc-tenant-42")
		}
	})
}

// ── 2. Signed Agent Cards (a2ac-bj5) ─────────────────────────────────────────

func TestSignedAgentCardVerification(t *testing.T) {
	_, runCLI := buildV101CLI(t)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	const kid = "e2e-signing-key-1"

	rawPub, err := priv.PublicKey.Bytes()
	if err != nil {
		t.Fatalf("public key bytes: %v", err)
	}
	coordLen := (len(rawPub) - 1) / 2
	xBuf, yBuf := rawPub[1:1+coordLen], rawPub[1+coordLen:]
	jwksJSON, err := json.Marshal(map[string]any{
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
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}

	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal PKIX: %v", err)
	}
	pemPath := filepath.Join(t.TempDir(), "pub.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0600); err != nil {
		t.Fatalf("write PEM: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	jwksURL := baseURL + "/.well-known/jwks.json"

	card := &a2a.AgentCard{
		Name:    "Signed E2E Agent",
		Version: "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL, a2a.TransportProtocolJSONRPC),
		},
		Skills: []a2a.AgentSkill{{ID: "echo", Name: "Echo"}},
	}
	unsignedBytes, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal unsigned card: %v", err)
	}
	signer, err := a2acrypto.NewSigner(a2acrypto.SignerConfig{
		PrivateKey: priv,
		KeyID:      kid,
		JWKSURL:    jwksURL,
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	sig, err := signer.Sign(t.Context(), unsignedBytes)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	card.Signatures = []a2a.AgentCardSignature{*sig}
	signedBytes, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal signed card: %v", err)
	}
	tamperedBytes := []byte(strings.Replace(string(signedBytes), "Signed E2E Agent", "Tampered Agent", 1))

	var mu sync.Mutex
	serveTampered := false

	handler := a2asrv.NewHandler(&inspectableExecutor{})
	mux := http.NewServeMux()
	mux.HandleFunc(a2asrv.WellKnownAgentCardPath, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		bad := serveTampered
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if bad {
			_, _ = w.Write(tamperedBytes)
			return
		}
		_, _ = w.Write(signedBytes)
	})
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksJSON)
	})
	mux.Handle("/", a2asrv.NewJSONRPCHandler(handler))

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Run("DiscoverVerifyJWKS", func(t *testing.T) {
		out, err := runCLI(nil, "discover", "-o", "text", "-u", baseURL, "--verify-signature", "--jwks-url", jwksURL)
		if err != nil {
			t.Fatalf("discover --verify-signature failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Signatures: 1 (alg=ES256 kid="+kid+")") {
			t.Errorf("discover output missing Signatures summary:\n%s", out)
		}
		if !strings.Contains(out, "VERIFIED") {
			t.Errorf("discover output missing VERIFIED status:\n%s", out)
		}
	})

	t.Run("CardGetVerifyPEM", func(t *testing.T) {
		out, err := runCLI(nil, "card", "get", "-o", "json", "-u", baseURL, "--verify-signature", "--public-key", pemPath)
		if err != nil {
			t.Fatalf("card get --verify-signature --public-key failed: %v\n%s", err, out)
		}
		var parsed map[string]any
		if jErr := json.Unmarshal([]byte(out), &parsed); jErr != nil {
			t.Fatalf("card get -o json returned invalid JSON: %v\n%s", jErr, out)
		}
	})

	t.Run("ConformanceVerifySignaturePass", func(t *testing.T) {
		out, err := runCLI(nil, "conformance", "-o", "json", "-u", baseURL, "--verify-signature", "--jwks-url", jwksURL)
		if err != nil {
			t.Fatalf("conformance --verify-signature failed: %v\n%s", err, out)
		}
		var rep struct {
			Passed  bool `json:"passed"`
			Results []struct {
				Name   string `json:"name"`
				Passed bool   `json:"passed"`
			} `json:"results"`
		}
		if jErr := json.Unmarshal([]byte(out), &rep); jErr != nil {
			t.Fatalf("parse conformance JSON: %v\n%s", jErr, out)
		}
		if !rep.Passed {
			t.Fatalf("conformance report passed=false:\n%s", out)
		}
		found := false
		for _, r := range rep.Results {
			if r.Name == "AgentCard signature" && r.Passed {
				found = true
			}
		}
		if !found {
			t.Errorf("conformance results missing passing 'AgentCard signature' check:\n%s", out)
		}
	})

	t.Run("DiscoverTamperedCardFails", func(t *testing.T) {
		mu.Lock()
		serveTampered = true
		mu.Unlock()
		defer func() {
			mu.Lock()
			serveTampered = false
			mu.Unlock()
		}()

		out, err := runCLI(nil, "discover", "--no-cache", "-o", "json", "-u", baseURL, "--verify-signature", "--jwks-url", jwksURL)
		if err == nil {
			t.Fatalf("expected tampered card verification to fail, got success:\n%s", out)
		}
		if !strings.Contains(out, "A2ACLI_ERR_CARD_INVALID") {
			t.Errorf("expected A2ACLI_ERR_CARD_INVALID in error envelope, got:\n%s", out)
		}
	})
}

// ── 3. CancelTask metadata, --accept, and structuredinput (a2ac-ddk) ────────

type structuredInputExecutor struct {
	mu           sync.Mutex
	receivedData map[string]any
	receivedID   string
	receivedExts []string
}

func (e *structuredInputExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if callCtx, ok := a2asrv.CallContextFrom(ctx); ok {
			e.mu.Lock()
			e.receivedExts = callCtx.Extensions().RequestedURIs()
			e.mu.Unlock()
		}

		// Second turn: client replied with structured input part.
		if execCtx.StoredTask != nil {
			for _, p := range execCtx.Message.Parts {
				if meta, ok := structuredinput.GetPartMetadata(p); ok && meta.Type == structuredinput.PartTypeStructuredInput {
					if dataMap, ok := p.Data().(map[string]any); ok {
						e.mu.Lock()
						e.receivedID = meta.ID
						e.receivedData = dataMap
						e.mu.Unlock()
						reply := fmt.Sprintf("Confirmed email: %v", dataMap["email"])
						_ = yield(a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(reply)), nil)
						_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
						return
					}
				}
			}
			_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed,
				a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart("missing structured input part"))), nil)
			return
		}

		// First turn: emit input-required with a structured input schema request.
		if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
			return
		}
		schema := &jsonschema.Schema{
			Title:       "Contact Details",
			Description: "Provide an email address to continue",
			Type:        "object",
			Required:    []string{"email"},
			Properties: map[string]*jsonschema.Schema{
				"email": {Type: "string", Description: "Contact email address"},
			},
		}
		ev, err := structuredinput.NewRequestEvent(execCtx, &structuredinput.Request{
			ID:     "form-42",
			Schema: schema,
		}, a2a.NewTextPart("Please provide your contact details."))
		if err != nil {
			yield(nil, err)
			return
		}
		_ = yield(ev, nil)
	}
}

func (e *structuredInputExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func TestV101ProtocolSurfaces(t *testing.T) {
	_, runCLI := buildV101CLI(t)

	t.Run("AcceptModesAndCancelMetadata", func(t *testing.T) {
		interceptor := &tenantCaptureInterceptor{}
		execImpl := &inspectableExecutor{parkTask: true}
		handler := a2asrv.NewHandler(execImpl, a2asrv.WithCallInterceptors(interceptor))

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		baseURL := "http://" + ln.Addr().String()
		card := &a2a.AgentCard{
			Name: "Protocol Surface Agent",
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface(baseURL, a2a.TransportProtocolJSONRPC),
			},
		}
		mux := http.NewServeMux()
		mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
		mux.Handle("/", a2asrv.NewJSONRPCHandler(handler))
		srv := &http.Server{Handler: mux}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })

		// 1. --accept propagates AcceptedOutputModes on SendMessage.
		out, err := runCLI(nil, "send", "hi", "-o", "json", "-u", baseURL, "--accept", "text/plain", "--accept", "application/json")
		if err != nil {
			t.Fatalf("send --accept failed: %v\n%s", err, out)
		}
		execImpl.mu.Lock()
		gotModes := slices.Clone(execImpl.acceptModes)
		execImpl.mu.Unlock()
		wantModes := []string{"text/plain", "application/json"}
		if !slices.Equal(gotModes, wantModes) {
			t.Errorf("ExecutorContext.AcceptedOutputModes = %v, want %v", gotModes, wantModes)
		}

		task := unwrapSendTask(t, []byte(out))
		taskID, _ := task["id"].(string)
		if taskID == "" {
			t.Fatalf("send output missing task id: %s", out)
		}

		// 2. task cancel --metadata delivers Metadata on CancelTaskRequest.
		out, err = runCLI(nil, "task", "cancel", taskID, "-o", "json", "-u", baseURL,
			"--metadata", "reason=user-abort",
			"--metadata", `{"source":"e2e"}`)
		if err != nil {
			t.Fatalf("task cancel --metadata failed: %v\n%s", err, out)
		}
		gotMeta := interceptor.metadata()
		if gotMeta["reason"] != "user-abort" || gotMeta["source"] != "e2e" {
			t.Errorf("CancelTaskRequest.Metadata = %#v, want reason=user-abort and source=e2e", gotMeta)
		}
	})

	t.Run("StructuredInputRoundTrip", func(t *testing.T) {
		siExec := &structuredInputExecutor{}
		handler := a2asrv.NewHandler(siExec)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		baseURL := "http://" + ln.Addr().String()
		card := &a2a.AgentCard{
			Name: "Structured Input Agent",
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface(baseURL, a2a.TransportProtocolJSONRPC),
			},
			Capabilities: a2a.AgentCapabilities{
				Extensions: []a2a.AgentExtension{
					structuredinput.NewExtension(structuredinput.Draft202012),
				},
			},
		}
		mux := http.NewServeMux()
		mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
		mux.Handle("/", a2asrv.NewJSONRPCHandler(handler))
		srv := &http.Server{Handler: mux}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })

		// Turn 1: send in -o json to get the task ID, then inspect with `get -o text`
		// to verify the structured input schema prompt renders cleanly.
		out1, err := runCLI(nil, "send", "start form", "-o", "json", "-u", baseURL)
		if err != nil {
			t.Fatalf("turn 1 send failed: %v\n%s", err, out1)
		}
		task1 := unwrapSendTask(t, []byte(out1))
		taskID, _ := task1["id"].(string)
		if taskID == "" {
			t.Fatalf("turn 1 missing task ID: %s", out1)
		}

		getOut, err := runCLI(nil, "get", taskID, "-o", "text", "-u", baseURL)
		if err != nil {
			t.Fatalf("get -o text failed: %v\n%s", err, getOut)
		}
		for _, wantSub := range []string{"STRUCTURED INPUT REQUIRED", "Request ID: form-42", "email (string, required)", "--structured-input"} {
			if !strings.Contains(getOut, wantSub) {
				t.Errorf("get -o text output missing %q:\n%s", wantSub, getOut)
			}
		}

		// Turn 2: reply with --structured-input (omitting --input-id to verify auto-detection).
		out2, err := runCLI(nil, "send", "--task", taskID, "--structured-input", `{"email":"alice@example.com"}`, "-o", "json", "-u", baseURL)
		if err != nil {
			t.Fatalf("turn 2 send --structured-input failed: %v\n%s", err, out2)
		}
		task2 := unwrapSendTask(t, []byte(out2))
		status2, _ := task2["status"].(map[string]any)
		if status2["state"] != "TASK_STATE_COMPLETED" {
			t.Errorf("turn 2 task state = %v, want TASK_STATE_COMPLETED\n%s", status2["state"], out2)
		}

		siExec.mu.Lock()
		gotID := siExec.receivedID
		gotData := siExec.receivedData
		gotExts := slices.Clone(siExec.receivedExts)
		siExec.mu.Unlock()

		if gotID != "form-42" {
			t.Errorf("server received structured input ID = %q, want %q", gotID, "form-42")
		}
		if gotData["email"] != "alice@example.com" {
			t.Errorf("server received structured input data = %#v, want email=alice@example.com", gotData)
		}
		if !slices.Contains(gotExts, structuredinput.URI) {
			t.Errorf("server received A2A-Extensions = %v, want %q", gotExts, structuredinput.URI)
		}
	})
}
