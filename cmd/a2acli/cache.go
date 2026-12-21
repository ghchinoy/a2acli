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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

const cardCacheTTL = 10 * time.Minute

type cachedCard struct {
	URL       string         `json:"url"`
	FetchedAt time.Time      `json:"fetchedAt"`
	ETag      string         `json:"etag,omitempty"`
	Card      *a2a.AgentCard `json:"card"`
}

func getCacheDir() (string, error) {
	userCache := os.Getenv("XDG_CACHE_HOME")
	if userCache == "" {
		var err error
		userCache, err = os.UserCacheDir()
		if err != nil {
			return "", err
		}
	}
	dir := filepath.Join(userCache, "a2acli", "cards")
	return dir, nil
}

func cacheFilePath(targetURL string) (string, error) {
	dir, err := getCacheDir()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(targetURL))
	hashStr := hex.EncodeToString(h[:])
	return filepath.Join(dir, hashStr+".json"), nil
}

// loadCachedCardEntry reads a cached AgentCard from disk and reports whether
// it is still fresh within cardCacheTTL. Even when fresh is false, the returned
// entry may carry an ETag suitable for conditional If-None-Match revalidation.
func loadCachedCardEntry(targetURL string) (*cachedCard, bool, error) {
	path, err := cacheFilePath(targetURL)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var cached cachedCard
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, false, err
	}
	if cached.Card == nil {
		return nil, false, os.ErrNotExist
	}
	fresh := time.Since(cached.FetchedAt) <= cardCacheTTL
	return &cached, fresh, nil
}

func loadCachedCard(targetURL string) (*cachedCard, error) {
	cached, fresh, err := loadCachedCardEntry(targetURL)
	if err != nil {
		return nil, err
	}
	if !fresh {
		return nil, os.ErrNotExist
	}
	return cached, nil
}

func saveCachedCard(targetURL string, card *a2a.AgentCard) error {
	return saveCachedCardWithETag(targetURL, card, "")
}

func saveCachedCardWithETag(targetURL string, card *a2a.AgentCard, etag string) error {
	if card == nil {
		return nil
	}
	path, err := cacheFilePath(targetURL)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	cached := cachedCard{
		URL:       targetURL,
		FetchedAt: time.Now(),
		ETag:      strings.TrimSpace(etag),
		Card:      card,
	}
	data, err := json.MarshalIndent(cached, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

// fetchAgentCardWithETag fetches an AgentCard over HTTP(S) with conditional
// ETag revalidation (If-None-Match / 304 Not Modified) when prev carries an
// ETag and --no-cache is not set. Non-HTTP schemes (such as file://) delegate
// directly to getResolver().
func fetchAgentCardWithETag(ctx context.Context, targetURL string, prev *cachedCard) (*a2a.AgentCard, string, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, "", fmt.Errorf("invalid target URL %q: %w", targetURL, err)
	}
	if u.Scheme == "file" {
		card, err := getResolver().Resolve(ctx, targetURL)
		return card, "", err
	}

	fetchURL, err := resolveCardFetchURL(targetURL)
	if err != nil {
		return nil, "", err
	}

	t := requestTimeout
	if t == 0 {
		t = 15 * time.Second
	}
	httpClient := &http.Client{Timeout: t}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, "", err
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
	if !noCache && prev != nil && prev.ETag != "" {
		req.Header.Set("If-None-Match", prev.ETag)
		verboseLog("revalidating AgentCard with If-None-Match: %s", prev.ETag)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("card request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified && prev != nil && prev.Card != nil {
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		if etag == "" {
			etag = prev.ETag
		}
		verboseLog("AgentCard not modified (HTTP 304); reusing cached card (ETag=%s)", etag)
		return prev.Card, etag, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("card request failed, status: %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, "", fmt.Errorf("reading AgentCard body: %w", err)
	}
	card, err := getResolver().CardParser(body)
	if err != nil {
		return nil, "", fmt.Errorf("parsing AgentCard: %w", err)
	}
	return card, strings.TrimSpace(resp.Header.Get("ETag")), nil
}
