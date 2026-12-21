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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	sdkoauth "github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
)

// FileGrantStore implements a2aclient/oauth.Store backed by 0600 JSON files
// under $XDG_CONFIG_HOME/a2acli/oauth-grants (default ~/.config/a2acli/oauth-grants).
type FileGrantStore struct {
	mu  sync.Mutex
	dir string
}

var _ sdkoauth.Store = (*FileGrantStore)(nil)

// DefaultGrantStoreDir returns the XDG-compliant directory for SDK OAuth grants.
func DefaultGrantStoreDir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "a2acli", "oauth-grants"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, ".config", "a2acli", "oauth-grants"), nil
}

// NewFileGrantStore returns a FileGrantStore rooted at dir (or the default XDG
// directory when dir is empty).
func NewFileGrantStore(dir string) (*FileGrantStore, error) {
	if dir == "" {
		var err error
		dir, err = DefaultGrantStoreDir()
		if err != nil {
			return nil, err
		}
	}
	return &FileGrantStore{dir: dir}, nil
}

func (s *FileGrantStore) grantPath(id string) string {
	h := sha256.Sum256([]byte(id))
	return filepath.Join(s.dir, hex.EncodeToString(h[:])+".json")
}

// List implements sdkoauth.Store.
func (s *FileGrantStore) List(_ context.Context) ([]sdkoauth.Grant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	grants := make([]sdkoauth.Grant, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			continue
		}
		var g sdkoauth.Grant
		if err := json.Unmarshal(data, &g); err != nil {
			continue
		}
		grants = append(grants, cloneGrant(g))
	}
	return grants, nil
}

// Get implements sdkoauth.Store.
func (s *FileGrantStore) Get(_ context.Context, id string) (*sdkoauth.Grant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.grantPath(id))
	if os.IsNotExist(err) {
		return nil, sdkoauth.ErrGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	var g sdkoauth.Grant
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, err
	}
	cloned := cloneGrant(g)
	return &cloned, nil
}

// Put implements sdkoauth.Store.
func (s *FileGrantStore) Put(_ context.Context, g sdkoauth.Grant) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cloneGrant(g), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.grantPath(g.ID()), data, 0600)
}

// Delete implements sdkoauth.Store.
func (s *FileGrantStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := os.Remove(s.grantPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// FindByResource returns the first stored grant whose Resource matches targetURL
// (ignoring trailing slashes).
func (s *FileGrantStore) FindByResource(ctx context.Context, targetURL string) (*sdkoauth.Grant, error) {
	grants, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	want := strings.TrimRight(targetURL, "/")
	for i := range grants {
		if strings.TrimRight(grants[i].Resource, "/") == want {
			g := cloneGrant(grants[i])
			return &g, nil
		}
	}
	return nil, nil
}

// DeleteByResource removes every stored grant whose Resource matches targetURL.
func (s *FileGrantStore) DeleteByResource(ctx context.Context, targetURL string) error {
	grants, err := s.List(ctx)
	if err != nil {
		return err
	}
	want := strings.TrimRight(targetURL, "/")
	for _, g := range grants {
		if strings.TrimRight(g.Resource, "/") == want {
			if err := s.Delete(ctx, g.ID()); err != nil {
				return err
			}
		}
	}
	return nil
}

// NewSDKManager constructs an a2aclient/oauth.Manager backed by FileGrantStore
// and configured with a2acli's CIMD DefaultClientID.
func NewSDKManager(store sdkoauth.Store, httpClient *http.Client, clients ...sdkoauth.Registration) *sdkoauth.Manager {
	return &sdkoauth.Manager{
		Clients:         clients,
		DefaultClientID: CIMDURL,
		Store:           store,
		HTTPClient:      httpClient,
	}
}

func cloneGrant(g sdkoauth.Grant) sdkoauth.Grant {
	g.Scopes = slices.Clone(g.Scopes)
	g.GrantedScopes = slices.Clone(g.GrantedScopes)
	return g
}
