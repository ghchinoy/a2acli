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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient/oauth/oauthtest"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

type chatEchoExecutor struct{}

func (chatEchoExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		var text string
		if execCtx.Message != nil {
			for _, p := range execCtx.Message.Parts {
				if tp, ok := p.Content.(a2a.Text); ok {
					text += string(tp)
				}
			}
		}
		reply := fmt.Sprintf("echo:%s (ctx=%s)", text, execCtx.ContextID)
		_ = yield(a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(reply)), nil)
		_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
}

func (chatEchoExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		_ = yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func TestChatREPLMultiTurn(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "a2acli")
	build := exec.Command("go", "build", "-o", bin, "../cmd/a2acli")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2acli: %v\nOutput:\n%s", err, out)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	card := &a2a.AgentCard{
		Name:    "Chat Echo Agent",
		Version: "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL, a2a.TransportProtocolJSONRPC),
		},
	}
	handler := a2asrv.NewHandler(chatEchoExecutor{})
	mux := http.NewServeMux()
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/", a2asrv.NewJSONRPCHandler(handler))
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cmd := exec.Command(bin, "chat", "-o", "json", "-u", baseURL)
	cmd.Env = append(os.Environ(),
		"GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore",
		"XDG_CACHE_HOME="+t.TempDir(),
	)
	cmd.Stdin = bytes.NewBufferString("first turn\nsecond turn\n/new\nthird turn\n/exit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a2acli chat failed: %v\nOutput:\n%s", err, out)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON turn lines, got %d:\n%s", len(lines), out)
	}

	var ctxIDs []string
	for i, line := range lines {
		task := unwrapSendTask(t, []byte(line))
		ctxID, _ := task["contextId"].(string)
		if ctxID == "" {
			t.Fatalf("turn %d missing contextId: %s", i+1, line)
		}
		ctxIDs = append(ctxIDs, ctxID)
	}

	if ctxIDs[0] != ctxIDs[1] {
		t.Errorf("turn 2 did not preserve turn 1 contextId: turn1=%q turn2=%q", ctxIDs[0], ctxIDs[1])
	}
	if ctxIDs[2] == ctxIDs[1] {
		t.Errorf("/new did not reset contextId: turn2=%q turn3=%q", ctxIDs[1], ctxIDs[2])
	}
	_ = json.Valid([]byte(lines[0]))
}

func runDeviceGrantLogin(t *testing.T, bin, agentURL, xdgConfig string, baseEnv []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "auth", "login", "--device", "-u", agentURL)
	cmd.Env = baseEnv
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start auth login --device: %v", err)
	}

	approve := oauthtest.Browser(t)
	var outBuf strings.Builder
	approved := false
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		outBuf.WriteString(line + "\n")
		if !approved && strings.Contains(line, "Visit:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && strings.HasPrefix(fields[1], "http") {
				approved = true
				go approve(fields[1])
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("auth login --device failed: %v\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), stderr.String())
	}
	if !approved {
		t.Fatalf("did not observe device verification URL in output:\n%s", outBuf.String())
	}
	if !strings.Contains(outBuf.String(), "Authenticated via OAuth") {
		t.Errorf("expected success confirmation, got:\n%s", outBuf.String())
	}

	grantsDir := filepath.Join(xdgConfig, "a2acli", "oauth-grants")
	entries, err := os.ReadDir(grantsDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persisted grant file in %s, err=%v count=%d", grantsDir, err, len(entries))
	}
	info, err := entries[0].Info()
	if err != nil {
		t.Fatalf("stat grant file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("grant file mode = %o, want 0600", perm)
	}
}

func TestOAuthDeviceGrantAndPlugin(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "a2acli")
	build := exec.Command("go", "build", "-o", bin, "../cmd/a2acli")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2acli: %v\nOutput:\n%s", err, out)
	}

	xdgConfig := t.TempDir()
	xdgCache := t.TempDir()
	baseEnv := append(os.Environ(),
		"GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore",
		"XDG_CONFIG_HOME="+xdgConfig,
		"XDG_CACHE_HOME="+xdgCache,
	)

	as := oauthtest.NewAuthServer(t, oauthtest.ServerOptions{CIMD: true})
	agent := oauthtest.NewProtectedAgent(t, as, oauthtest.AgentOptions{
		Card:    oauthtest.CardNone,
		JSONRPC: true,
		Scopes:  []string{"agent:invoke"},
	})

	t.Run("UnauthenticatedSendShowsAuthHint", func(t *testing.T) {
		cmd := exec.Command(bin, "send", "hello", "-u", agent.URL, "-o", "json")
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected unauthenticated send to fail, succeeded with:\n%s", out)
		}
		if !strings.Contains(string(out), "auth login") {
			t.Errorf("expected actionable 'auth login' hint in error output, got:\n%s", out)
		}
	})

	t.Run("DeviceGrantLoginStoresGrant", func(t *testing.T) {
		runDeviceGrantLogin(t, bin, agent.URL, xdgConfig, baseEnv)
	})

	t.Run("AuthStatusReportsSDKGrant", func(t *testing.T) {
		cmd := exec.Command(bin, "auth", "status", "-u", agent.URL, "-o", "json")
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("auth status failed: %v\nOutput:\n%s", err, out)
		}
		var status map[string]any
		if err := json.Unmarshal(out, &status); err != nil {
			t.Fatalf("parse auth status JSON: %v\nOutput:\n%s", err, out)
		}
		if status["source"] != "sdk-oauth-manager" {
			t.Errorf("source = %v, want sdk-oauth-manager", status["source"])
		}
		if status["has_token"] != true || status["expired"] != false || status["has_refresh"] != true {
			t.Errorf("unexpected grant status: %v", status)
		}
	})

	t.Run("AuthenticatedSendUsesOAuthPlugin", func(t *testing.T) {
		cmd := exec.Command(bin, "send", "hello oauth", "-u", agent.URL, "-o", "json")
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("authenticated send failed: %v\nOutput:\n%s", err, out)
		}
		if !strings.Contains(string(out), "hello oauth") {
			t.Errorf("expected echoed message in send response, got:\n%s", out)
		}
		if as.Hits("/device") == 0 || as.Hits("/token") == 0 {
			t.Errorf("expected device and token hits on AuthServer, got device=%d token=%d", as.Hits("/device"), as.Hits("/token"))
		}
	})

	t.Run("AuthLogoutClearsGrant", func(t *testing.T) {
		cmd := exec.Command(bin, "auth", "logout", "-u", agent.URL)
		cmd.Env = baseEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("auth logout failed: %v\nOutput:\n%s", err, out)
		}

		statusCmd := exec.Command(bin, "auth", "status", "-u", agent.URL)
		statusCmd.Env = baseEnv
		out, err := statusCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("auth status after logout failed: %v\nOutput:\n%s", err, out)
		}
		if !strings.Contains(string(out), "No token stored") {
			t.Errorf("expected 'No token stored' after logout, got:\n%s", out)
		}
	})
}
