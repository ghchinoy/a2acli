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
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/spf13/cobra"
)

// A2A v1.0.1 / a2a-go v2.8-2.9 flag variables.
var (
	tenantID           string   // --tenant (global), env A2ACLI_TENANT, config envs.<env>.tenant
	addTenant          string   // --tenant for `config env add`
	cancelMetadata     []string // --metadata on `cancel` / `task cancel`
	acceptModes        []string // --accept on `send`
	structuredInputArg string   // --structured-input on `send` (JSON or @file)
	structuredInputID  string   // --input-id on `send`
)

// resolveTenantEnv applies A2ACLI_TENANT when --tenant was not explicitly passed
// on the command line (flag > env > config-file > default).
func resolveTenantEnv() {
	if f := rootCmd.PersistentFlags().Lookup("tenant"); f != nil && f.Changed {
		return
	}
	if v := os.Getenv("A2ACLI_TENANT"); v != "" {
		tenantID = v
	}
}

// withTenantContext attaches the effective CLI tenant to ctx via a2a.AttachTenant.
func withTenantContext(ctx context.Context) context.Context {
	if tenantID == "" {
		return ctx
	}
	return a2a.AttachTenant(ctx, tenantID)
}

// cardWithTenantOverride returns a shallow copy of card whose SupportedInterfaces
// carry tenant when tenant is non-empty, ensuring a2aclient's tenantTransportDecorator
// propagates the explicit override across JSON-RPC, REST, and gRPC without mutating
// the original cached AgentCard. When tenant is empty, card is returned as-is so
// any AgentInterface.Tenant advertised by the server propagates automatically.
func cardWithTenantOverride(card *a2a.AgentCard, tenant string) *a2a.AgentCard {
	if card == nil || tenant == "" {
		return card
	}
	cloned := *card
	if len(card.SupportedInterfaces) > 0 {
		cloned.SupportedInterfaces = make([]*a2a.AgentInterface, len(card.SupportedInterfaces))
		for i, iface := range card.SupportedInterfaces {
			if iface == nil {
				continue
			}
			cp := *iface
			cp.Tenant = tenant
			cloned.SupportedInterfaces[i] = &cp
		}
	}
	return &cloned
}

// interfaceTenants returns deduplicated non-empty Tenant identifiers advertised
// across the AgentCard's SupportedInterfaces.
func interfaceTenants(card *a2a.AgentCard) []string {
	if card == nil {
		return nil
	}
	var tenants []string
	for _, iface := range card.SupportedInterfaces {
		if iface == nil {
			continue
		}
		t := strings.TrimSpace(iface.Tenant)
		if t != "" && !slices.Contains(tenants, t) {
			tenants = append(tenants, t)
		}
	}
	return tenants
}

// addCancelFlags registers the flag set shared by flat `cancel` and `task cancel`.
func addCancelFlags(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&cancelMetadata, "metadata", nil, "Metadata to attach to CancelTask (key=value or JSON object; repeatable)")
}

// parseMetadataFlags parses repeatable --metadata values (either key=value pairs
// or JSON objects) into a single map[string]any.
func parseMetadataFlags(entries []string) (map[string]any, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]any)
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(s), &obj); err != nil {
				return nil, fmt.Errorf("invalid JSON metadata %q: %w", raw, err)
			}
			for k, v := range obj {
				out[k] = v
			}
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid metadata %q: expected key=value or JSON object", raw)
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// buildSendConfig constructs SendMessageConfig with ReturnImmediately and any
// --accept output MIME modes.
func buildSendConfig(returnImmediately bool) *a2a.SendMessageConfig {
	cfg := &a2a.SendMessageConfig{
		ReturnImmediately: returnImmediately,
	}
	if modes := normalizeStringList(acceptModes); len(modes) > 0 {
		cfg.AcceptedOutputModes = modes
	}
	return cfg
}

// parseStructuredInputPayload decodes --structured-input from either inline JSON
// or a @path file reference.
func parseStructuredInputPayload(raw string) (any, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty structured input payload")
	}
	var dataBytes []byte
	if strings.HasPrefix(s, "@") {
		path := strings.TrimPrefix(s, "@")
		var err error
		dataBytes, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading structured input file %q: %w", path, err)
		}
	} else {
		dataBytes = []byte(s)
	}
	var val any
	if err := json.Unmarshal(dataBytes, &val); err != nil {
		return nil, fmt.Errorf("invalid structured input JSON: %w", err)
	}
	return val, nil
}

// renderStructuredInputPrompt inspects an input-required task for an
// a2aext/structuredinput schema request (and any validation errors) and prints a
// concise, actionable prompt in human-readable modes.
func renderStructuredInputPrompt(task *a2a.Task) {
	if task == nil || task.Status.State != a2a.TaskStateInputRequired {
		return
	}
	req, err := structuredinput.PendingRequest(task)
	if err != nil {
		fmt.Printf("\n%s %v\n", StyleWarn.Render("Structured Input (parse warning):"), err)
		return
	}
	if req == nil {
		return
	}

	fmt.Printf("\n%s\n", StyleAccent.Render("--- STRUCTURED INPUT REQUIRED ---"))
	if req.ID != "" {
		fmt.Printf("Request ID: %s\n", req.ID)
	}
	if req.Schema != nil {
		if req.Schema.Title != "" {
			fmt.Printf("Title:      %s\n", req.Schema.Title)
		}
		if req.Schema.Description != "" {
			fmt.Printf("Summary:    %s\n", req.Schema.Description)
		}
		if len(req.Schema.Properties) > 0 {
			reqSet := make(map[string]bool, len(req.Schema.Required))
			for _, r := range req.Schema.Required {
				reqSet[r] = true
			}
			keys := make([]string, 0, len(req.Schema.Properties))
			for k := range req.Schema.Properties {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			fmt.Println("Fields:")
			for _, k := range keys {
				prop := req.Schema.Properties[k]
				typ := prop.Type
				if typ == "" && len(prop.Types) > 0 {
					typ = strings.Join(prop.Types, "|")
				}
				if typ == "" {
					typ = "any"
				}
				marker := "optional"
				if reqSet[k] {
					marker = "required"
				}
				line := fmt.Sprintf("  - %s (%s, %s)", k, typ, marker)
				if prop.Description != "" {
					line += ": " + prop.Description
				}
				fmt.Println(line)
			}
		}
	}

	if valOut, vErr := structuredinput.ParseValidationOutput(task.Status.Message); vErr == nil && valOut != nil && !valOut.Valid {
		fmt.Printf("%s\n", StyleFail.Render("Validation Errors:"))
		for _, item := range valOut.Errors {
			if item.Error != "" {
				fmt.Printf("  - %s: %s\n", item.InstanceLocation, item.Error)
			}
		}
	}

	idFlag := ""
	if req.ID != "" {
		idFlag = fmt.Sprintf(" --input-id %s", req.ID)
	}
	fmt.Printf("Hint: a2acli send --task %s%s --structured-input '{...}'\n", task.ID, idFlag)
}
