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

	"github.com/a2aproject/a2a-go/v2/a2a"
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
