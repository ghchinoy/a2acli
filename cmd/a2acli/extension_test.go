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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/spf13/cobra"
)

func TestNormalizeExtensions(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "empty",
			in:   nil,
			want: nil,
		},
		{
			name: "single_trimmed",
			in:   []string{"  https://a2ui.org/a2a-extension/a2ui/v1.0  "},
			want: []string{"https://a2ui.org/a2a-extension/a2ui/v1.0"},
		},
		{
			name: "comma_separated_and_deduped",
			in: []string{
				"https://example.com/ext/a, https://example.com/ext/b",
				"https://example.com/ext/a",
				" , ",
				"https://example.com/ext/c",
			},
			want: []string{
				"https://example.com/ext/a",
				"https://example.com/ext/b",
				"https://example.com/ext/c",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeExtensions(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Errorf("normalizeExtensions(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParamInterceptor_Extensions(t *testing.T) {
	interceptor := &paramInterceptor{
		extensions: []string{
			"https://a2ui.org/a2a-extension/a2ui/v1.0",
			"https://example.com/ext/custom",
		},
	}
	req := &a2aclient.Request{}
	if _, _, err := interceptor.Before(t.Context(), req); err != nil {
		t.Fatalf("paramInterceptor.Before() unexpected error: %v", err)
	}

	want := []string{"https://a2ui.org/a2a-extension/a2ui/v1.0, https://example.com/ext/custom"}
	if got := req.ServiceParams.Get(a2a.SvcParamExtensions); !slices.Equal(got, want) {
		t.Errorf("ServiceParams.Get(%q) = %v, want %v", a2a.SvcParamExtensions, got, want)
	}
	if legacy := req.ServiceParams.Get("X-A2A-Extensions"); len(legacy) > 0 {
		t.Errorf("legacy X-A2A-Extensions unexpectedly set to %v", legacy)
	}
}

func TestExtensionFlagParsing(t *testing.T) {
	orig := extensions
	t.Cleanup(func() { extensions = orig })
	extensions = nil

	cmd := &cobra.Command{Use: "test"}
	addGlobalFlags(cmd)

	args := []string{
		"--extension", "https://example.com/ext/one",
		"--extension", "https://example.com/ext/two,https://example.com/ext/three",
	}
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("cmd.ParseFlags(%v) unexpected error: %v", args, err)
	}

	got := normalizeExtensions(extensions)
	want := []string{
		"https://example.com/ext/one",
		"https://example.com/ext/two",
		"https://example.com/ext/three",
	}
	if !slices.Equal(got, want) {
		t.Errorf("normalizeExtensions(extensions) = %v, want %v", got, want)
	}
}

func TestExtensionRequiredErrorHint(t *testing.T) {
	card := &a2a.AgentCard{
		Name: "Ext Agent",
		Capabilities: a2a.AgentCapabilities{
			Extensions: []a2a.AgentExtension{
				{URI: "https://example.com/ext/optional", Required: false},
				{URI: "https://example.com/ext/required", Required: true},
			},
		},
	}

	sdkErr := &a2a.Error{Err: a2a.ErrExtensionSupportRequired}
	wrapped := fmt.Errorf("rpc failed: %w", sdkErr)

	if !isExtensionRequired(wrapped) {
		t.Errorf("isExtensionRequired(%v) = false, want true", wrapped)
	}
	if got := classifyError(wrapped); got != "EXTENSION_SUPPORT_REQUIRED" {
		t.Errorf("classifyError(%v) = %q, want %q", wrapped, got, "EXTENSION_SUPPORT_REQUIRED")
	}

	hint := protocolErrorHint(wrapped, card, "fallback")
	if !strings.Contains(hint, "https://example.com/ext/required") || !strings.Contains(hint, "--extension") {
		t.Errorf("protocolErrorHint(%v, card) = %q, want required URI and --extension flag", wrapped, hint)
	}
	if strings.Contains(hint, "https://example.com/ext/optional") {
		t.Errorf("protocolErrorHint(%v, card) = %q, must not list optional extensions", wrapped, hint)
	}
}
