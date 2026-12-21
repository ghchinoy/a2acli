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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

func TestResolveAgentCard_ETag304Revalidation(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	origNoCache := noCache
	t.Cleanup(func() { noCache = origNoCache })
	noCache = false

	const etagVal = `"card-v1"`
	var hits atomic.Int32
	var got304 atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != a2asrv.WellKnownAgentCardPath {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if r.Header.Get("If-None-Match") == etagVal {
			got304.Add(1)
			w.Header().Set("ETag", etagVal)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etagVal)
		_ = json.NewEncoder(w).Encode(&a2a.AgentCard{
			Name:    "ETag Agent",
			Version: "1.0.0",
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface("http://"+r.Host, a2a.TransportProtocolJSONRPC),
			},
		})
	}))
	defer srv.Close()

	// 1. Cold fetch stores card + ETag.
	card1, err := resolveAgentCard(t.Context(), srv.URL)
	if err != nil {
		t.Fatalf("resolveAgentCard(%q) cold fetch failed: %v", srv.URL, err)
	}
	if card1.Name != "ETag Agent" {
		t.Errorf("card1.Name = %q, want %q", card1.Name, "ETag Agent")
	}

	// 2. Age the cached file past cardCacheTTL while preserving its ETag.
	path, err := cacheFilePath(srv.URL)
	if err != nil {
		t.Fatalf("cacheFilePath: %v", err)
	}
	entry, _, err := loadCachedCardEntry(srv.URL)
	if err != nil || entry.ETag != etagVal {
		t.Fatalf("loadCachedCardEntry = (%+v, %v), want ETag=%q", entry, err, etagVal)
	}
	entry.FetchedAt = time.Now().Add(-30 * time.Minute)
	raw, _ := json.Marshal(entry)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatalf("write aged cache entry: %v", err)
	}

	// 3. Expired fetch sends If-None-Match and handles HTTP 304 cleanly.
	card2, err := resolveAgentCard(t.Context(), srv.URL)
	if err != nil {
		t.Fatalf("resolveAgentCard(%q) 304 revalidation failed: %v", srv.URL, err)
	}
	if card2.Name != "ETag Agent" {
		t.Errorf("card2.Name = %q, want %q", card2.Name, "ETag Agent")
	}
	if got304.Load() != 1 {
		t.Errorf("server 304 count = %d, want 1", got304.Load())
	}

	// 4. Subsequent fetch within refreshed TTL serves from cache with 0 new hits.
	beforeHits := hits.Load()
	if _, err := resolveAgentCard(t.Context(), srv.URL); err != nil {
		t.Fatalf("resolveAgentCard(%q) post-304 cached fetch failed: %v", srv.URL, err)
	}
	if hits.Load() != beforeHits {
		t.Errorf("hits after 304 refresh = %d, want %d (served from refreshed cache)", hits.Load(), beforeHits)
	}
}

func TestChatSlashCommands(t *testing.T) {
	card := &a2a.AgentCard{
		Name:        "Chat Test Agent",
		Version:     "2.0.0",
		Description: "Helpful test agent",
		Skills:      []a2a.AgentSkill{{ID: "greet", Name: "Greet"}},
	}
	state := &chatSessionState{contextID: "ctx-1", taskID: "task-1"}

	if handled, _, _ := handleChatSlashCommand("hello world", card, state); handled {
		t.Errorf("normal message was treated as slash command")
	}

	handled, quit, out := handleChatSlashCommand("/context", card, state)
	if !handled || quit || !strings.Contains(out, "ctx-1") || !strings.Contains(out, "task-1") {
		t.Errorf("/context = (%v, %v, %q), want ctx-1 and task-1", handled, quit, out)
	}

	handled, quit, out = handleChatSlashCommand("/card", card, state)
	if !handled || quit || !strings.Contains(out, "Chat Test Agent") || !strings.Contains(out, "greet") {
		t.Errorf("/card = (%v, %v, %q), want agent name and skill", handled, quit, out)
	}

	handled, quit, _ = handleChatSlashCommand("/new", card, state)
	if !handled || quit || state.contextID != "" || state.taskID != "" {
		t.Errorf("/new did not clear session state: %+v", state)
	}

	handled, quit, _ = handleChatSlashCommand("/exit", card, state)
	if !handled || !quit {
		t.Errorf("/exit = (%v, %v), want (true, true)", handled, quit)
	}
}

func TestApplyChatResult_ContextAndTaskContinuity(t *testing.T) {
	state := &chatSessionState{}

	// Input-required retains both contextID and taskID.
	t1 := &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-42",
		Status: a2a.TaskStatus{
			State:   a2a.TaskStateInputRequired,
			Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Need more info")),
		},
	}
	r1 := applyChatResult(state, t1)
	if state.contextID != "ctx-42" || state.taskID != "task-1" || r1.Text != "Need more info" {
		t.Errorf("after input-required: state=%+v res=%+v", state, r1)
	}

	// Completed task preserves contextID and clears taskID so next turn continues context.
	t2 := &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-42",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{
			{Parts: a2a.ContentParts{a2a.NewTextPart("All done")}},
		},
	}
	r2 := applyChatResult(state, t2)
	if state.contextID != "ctx-42" || state.taskID != "" || r2.Text != "All done" {
		t.Errorf("after completed: state=%+v res=%+v", state, r2)
	}
}

func TestChatModel_BubbleTeaV2Lifecycle(t *testing.T) {
	card := &a2a.AgentCard{Name: "TUI Agent"}
	state := &chatSessionState{contextID: "ctx-7"}
	m := newChatModel(t.Context(), nil, card, state)

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	cm := updated.(chatModel)
	if cm.width != 100 {
		t.Errorf("WindowSizeMsg width = %d, want 100", cm.width)
	}

	updated, _ = cm.Update(chatReplyMsg{Text: "Hello back", ContextID: "ctx-7"})
	cm = updated.(chatModel)
	view := cm.View()
	if !strings.Contains(view.Content, "TUI Agent") || !strings.Contains(view.Content, "Hello back") {
		t.Errorf("chatModel.View() missing agent name or reply:\n%s", view.Content)
	}
}
