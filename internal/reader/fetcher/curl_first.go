// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"

	"miniflux.app/v2/internal/config"
)

// This file implements a local-fork option: an optional JSON config file
// (config option FETCH_VIA_CURL_CONFIG_FILE) listing hosts and feed URL
// prefixes that must be fetched with curl right away, skipping the Go
// fetcher. Some sites (e.g. bleepingcomputer.com) fingerprint the Go
// TLS/HTTP stack and answer it with a Cloudflare challenge while the same
// URL works from curl on the same host; for a known host, going straight to
// curl avoids the doomed Go request entirely.
//
// The list deliberately lives in a JSON file, not in the database: the
// metadata is tiny, and keeping it out of the schema leaves the upstream
// database schema completely unchanged.
//
// The file is re-read whenever its modification time changes (checked on
// each fetch), so editing it takes effect without restarting Miniflux.
// When the option is unset, or the file is missing or malformed, the
// feature is disabled and the fetcher behaves exactly as upstream plus the
// Cloudflare-challenge curl fallback.

// curlFirstConfig is the parsed content of the JSON config file.
type curlFirstConfig struct {
	Hosts    []string `json:"hosts"`
	FeedURLs []string `json:"feed_urls"`
}

// matches reports whether the given request URL is listed for curl-first
// fetching, by host name (case-insensitive) or by feed URL prefix.
func (c *curlFirstConfig) matches(requestURL *url.URL) bool {
	if c == nil || requestURL == nil {
		return false
	}

	hostname := requestURL.Hostname()
	for _, host := range c.Hosts {
		if strings.EqualFold(strings.TrimSpace(host), hostname) {
			return true
		}
	}

	urlString := requestURL.String()
	for _, prefix := range c.FeedURLs {
		if prefix = strings.TrimSpace(prefix); prefix != "" && strings.HasPrefix(urlString, prefix) {
			return true
		}
	}

	return false
}

var (
	curlFirstCacheMutex   sync.Mutex
	curlFirstCachePath    string
	curlFirstCacheModTime os.FileInfo
	curlFirstCacheConfig  *curlFirstConfig
)

// loadCurlFirstConfig returns the current curl-first list, or nil when the
// feature is disabled or the file cannot be used. The parsed result is
// cached and only reloaded when the file path or its modification time
// changes.
func loadCurlFirstConfig() *curlFirstConfig {
	if config.Opts == nil {
		return nil
	}

	path := strings.TrimSpace(config.Opts.FetchViaCurlConfigFile())
	if path == "" {
		return nil
	}

	info, err := os.Stat(path)
	if err != nil {
		// Missing or unreadable file: feature disabled, not an error.
		return nil
	}

	curlFirstCacheMutex.Lock()
	defer curlFirstCacheMutex.Unlock()

	if curlFirstCachePath == path && curlFirstCacheModTime != nil && info.ModTime().Equal(curlFirstCacheModTime.ModTime()) && info.Size() == curlFirstCacheModTime.Size() {
		return curlFirstCacheConfig
	}

	parsed := parseCurlFirstConfigFile(path)
	curlFirstCachePath = path
	curlFirstCacheModTime = info
	curlFirstCacheConfig = parsed
	return parsed
}

func parseCurlFirstConfigFile(path string) *curlFirstConfig {
	content, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("Unable to read the fetch-via-curl config file, curl-first fetching disabled",
			slog.String("path", path),
			slog.Any("error", err))
		return nil
	}

	var parsed curlFirstConfig
	if err := json.Unmarshal(content, &parsed); err != nil {
		slog.Warn("Unable to parse the fetch-via-curl config file, curl-first fetching disabled",
			slog.String("path", path),
			slog.Any("error", err))
		return nil
	}

	return &parsed
}

// fetchViaCurlFirst reports whether this request should be fetched with
// curl before trying the Go fetcher.
func fetchViaCurlFirst(requestURL *url.URL) bool {
	return loadCurlFirstConfig().matches(requestURL)
}
