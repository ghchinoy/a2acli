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
	"encoding/json"
	"iter"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// TestExtensionFlagOnTheWire proves that --extension attaches the canonical
// A2A v1.0 A2A-Extensions header (never the legacy X-A2A-Extensions header),
// joins multiple repeatable URIs cleanly, and surfaces an actionable hint when
// a server responds with ExtensionSupportRequiredError.
func TestExtensionFlagOnTheWire(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "a2acli")
	build := exec.Command("go", "build", "-o", bin, "../cmd/a2acli")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2acli: %v\nOutput:\n%s", err, out)
	}

	capture := &headerCapture{byPath: map[string]http.Header{}}
	srvURL, closeSrv := newCapturingServer(t, capture)
	defer closeSrv()

	cacheDir := t.TempDir()
	runCLI := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(),
			"GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore",
			"XDG_CACHE_HOME="+cacheDir,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	const extA = "https://a2ui.org/a2a-extension/a2ui/v1.0"
	const extB = "https://example.com/a2a-extension/trace/v1.0"

	t.Run("SingleExtension", func(t *testing.T) {
		capture.reset()
		out, err := runCLI("send", "hi", "-o", "json", "-u", srvURL, "--extension", extA)
		if err != nil {
			t.Fatalf("send --extension failed: %v\n%s", err, out)
		}
		hdr := capture.get("/")
		if got := hdr.Get("A2A-Extensions"); got != extA {
			t.Errorf("A2A-Extensions header = %q, want %q", got, extA)
		}
		if legacy := hdr.Get("X-A2A-Extensions"); legacy != "" {
			t.Errorf("legacy X-A2A-Extensions header = %q, want empty", legacy)
		}
	})

	t.Run("RepeatableExtensions", func(t *testing.T) {
		capture.reset()
		out, err := runCLI("send", "hi", "-o", "json", "-u", srvURL, "--extension", extA, "--extension", extB)
		if err != nil {
			t.Fatalf("send repeatable --extension failed: %v\n%s", err, out)
		}
		want := extA + ", " + extB
		if got := capture.get("/").Get("A2A-Extensions"); got != want {
			t.Errorf("A2A-Extensions header = %q, want %q", got, want)
		}
	})

	t.Run("ExtensionSupportRequiredHint", func(t *testing.T) {
		reqSrvURL, closeReqSrv := newRequiredExtensionServer(t, extA)
		defer closeReqSrv()

		out, err := runCLI("send", "hi", "-o", "json", "-u", reqSrvURL)
		if err == nil {
			t.Fatalf("expected ExtensionSupportRequired failure, got success:\n%s", out)
		}
		var env struct {
			Error struct {
				Code string `json:"code"`
				Hint string `json:"hint"`
			} `json:"error"`
		}
		if jErr := json.Unmarshal([]byte(out), &env); jErr != nil {
			t.Fatalf("failed to parse error envelope JSON: %v\nOutput:\n%s", jErr, out)
		}
		if env.Error.Code != "EXTENSION_SUPPORT_REQUIRED" {
			t.Errorf("error.code = %q, want %q", env.Error.Code, "EXTENSION_SUPPORT_REQUIRED")
		}
		if !strings.Contains(env.Error.Hint, extA) || !strings.Contains(env.Error.Hint, "--extension") {
			t.Errorf("error.hint = %q, want required extension URI %q and --extension flag", env.Error.Hint, extA)
		}
	})
}

type requiredExtExecutor struct{}

func (requiredExtExecutor) Execute(_ context.Context, _ *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(nil, a2a.ErrExtensionSupportRequired)
	}
}

func (requiredExtExecutor) Cancel(_ context.Context, _ *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

func newRequiredExtensionServer(t *testing.T, requiredURI string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	card := &a2a.AgentCard{
		Name:    "Required Extension Agent",
		Version: "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL, a2a.TransportProtocolJSONRPC),
		},
		Capabilities: a2a.AgentCapabilities{
			Extensions: []a2a.AgentExtension{
				{URI: requiredURI, Required: true},
			},
		},
	}
	handler := a2asrv.NewHandler(requiredExtExecutor{})
	mux := http.NewServeMux()
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/", a2asrv.NewJSONRPCHandler(handler))

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return baseURL, func() { _ = srv.Close() }
}
