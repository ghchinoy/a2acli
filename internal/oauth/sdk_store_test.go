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

package oauth

import (
	"errors"
	"os"
	"testing"
	"time"

	sdkoauth "github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
)

func TestFileGrantStoreCRUD(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileGrantStore(dir)
	if err != nil {
		t.Fatalf("NewFileGrantStore(%q) unexpected error: %v", dir, err)
	}

	grant := sdkoauth.Grant{
		Endpoints: sdkoauth.Endpoints{
			Issuer:        "https://auth.example.com",
			Token:         "https://auth.example.com/token",
			Authorization: "https://auth.example.com/authorize",
		},
		ClientID:      CIMDURL,
		ClientSource:  sdkoauth.ClientSourceCIMD,
		Resource:      "https://agent.example.com",
		Scopes:        []string{"a2a:read"},
		GrantedScopes: []string{"a2a:read"},
		AccessToken:   "tok-abc-123",
		RefreshToken:  "ref-xyz-789",
		ExpiresAt:     time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}

	if err := store.Put(t.Context(), grant); err != nil {
		t.Fatalf("FileGrantStore.Put() unexpected error: %v", err)
	}

	// Verify file permissions are 0600.
	info, err := os.Stat(store.grantPath(grant.ID()))
	if err != nil {
		t.Fatalf("stat grant file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("grant file mode = %o, want 0600", perm)
	}

	got, err := store.Get(t.Context(), grant.ID())
	if err != nil {
		t.Fatalf("FileGrantStore.Get(%q) unexpected error: %v", grant.ID(), err)
	}
	if got.AccessToken != grant.AccessToken || got.RefreshToken != grant.RefreshToken {
		t.Errorf("Get() tokens = (%q, %q), want (%q, %q)", got.AccessToken, got.RefreshToken, grant.AccessToken, grant.RefreshToken)
	}

	byRes, err := store.FindByResource(t.Context(), "https://agent.example.com/")
	if err != nil || byRes == nil || byRes.AccessToken != grant.AccessToken {
		t.Fatalf("FindByResource() = (%+v, %v), want token %q", byRes, err, grant.AccessToken)
	}

	list, err := store.List(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("List() = (%d items, %v), want 1 item", len(list), err)
	}

	if err := store.DeleteByResource(t.Context(), "https://agent.example.com"); err != nil {
		t.Fatalf("DeleteByResource() unexpected error: %v", err)
	}

	if _, err := store.Get(t.Context(), grant.ID()); !errors.Is(err, sdkoauth.ErrGrantNotFound) {
		t.Errorf("Get() after delete = %v, want ErrGrantNotFound", err)
	}
}
