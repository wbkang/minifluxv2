// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
)

// configureFeedQuirksOptions parses test options from the environment
// (including FEED_QUIRKS_CONFIG_FILE) and resets the quirks cache.
func configureFeedQuirksOptions(t *testing.T) {
	t.Helper()

	configParser := config.NewConfigParser()
	parsedOptions, err := configParser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to configure test options: %v", err)
	}

	previousOptions := config.Opts
	config.Opts = parsedOptions
	t.Cleanup(func() { config.Opts = previousOptions })

	feedQuirksCacheMutex.Lock()
	feedQuirksCachePath = ""
	feedQuirksCacheModTime = nil
	feedQuirksCacheConfig = nil
	feedQuirksCacheMutex.Unlock()
}

func writeFeedQuirksConfigFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "feed-quirks.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("Unable to write feed quirks config file: %v", err)
	}
	return path
}

func TestFeedQuirksWithMissingConfigFile(t *testing.T) {
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", filepath.Join(t.TempDir(), "does-not-exist.json"))
	configureFeedQuirksOptions(t)

	if loadFeedQuirksConfig() != nil {
		t.Fatal("Expected no quirks config when the config file is missing")
	}

	requestURL, _ := url.Parse("https://www.bleepingcomputer.com/feed/")
	quirks := resolveFeedQuirks(358, requestURL.String(), requestURL)
	if quirks.FetchViaCurl != nil {
		t.Fatal("Expected no fetch_via_curl quirk when the config file is missing")
	}
}

func TestFeedQuirksWithMalformedConfigFile(t *testing.T) {
	path := writeFeedQuirksConfigFile(t, "{not json")
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	configureFeedQuirksOptions(t)

	if loadFeedQuirksConfig() != nil {
		t.Fatal("Expected no quirks config when the config file is malformed")
	}
}

func TestFeedQuirksMatchingAndPrecedence(t *testing.T) {
	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"host": "example.com"}, "quirks": {"user_agent": "Host Agent", "disable_http2": true}},
		{"match": {"feed_id": 42}, "quirks": {"user_agent": "Feed Agent"}},
		{"match": {"feed_url_prefix": "https://example.com/feeds/"}, "quirks": {"cookie": "a=b"}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	configureFeedQuirksOptions(t)

	// All three rules match: the later feed_id rule overrides the host
	// rule's user agent per key, while the keys it does not set survive.
	feedURL := "https://example.com/feeds/tech.xml"
	requestURL, _ := url.Parse(feedURL)
	quirks := resolveFeedQuirks(42, feedURL, requestURL)
	if quirks.UserAgent == nil || *quirks.UserAgent != "Feed Agent" {
		t.Fatalf("Expected the later rule to override the user agent, got %v", quirks.UserAgent)
	}
	if quirks.DisableHTTP2 == nil || !*quirks.DisableHTTP2 {
		t.Fatalf("Expected the host rule's disable_http2 to survive the merge, got %v", quirks.DisableHTTP2)
	}
	if quirks.Cookie == nil || *quirks.Cookie != "a=b" {
		t.Fatalf("Expected the prefix rule's cookie, got %v", quirks.Cookie)
	}

	// Only the host rule matches a different feed on the same host.
	otherURL := "https://example.com/other.xml"
	otherRequestURL, _ := url.Parse(otherURL)
	quirks = resolveFeedQuirks(7, otherURL, otherRequestURL)
	if quirks.UserAgent == nil || *quirks.UserAgent != "Host Agent" {
		t.Fatalf("Expected the host rule's user agent, got %v", quirks.UserAgent)
	}
	if quirks.Cookie != nil {
		t.Fatalf("Expected no cookie quirk for a non-matching prefix, got %v", *quirks.Cookie)
	}

	// Nothing matches a different host and feed ID.
	foreignURL := "https://other.org/feeds/tech.xml"
	foreignRequestURL, _ := url.Parse(foreignURL)
	quirks = resolveFeedQuirks(7, foreignURL, foreignRequestURL)
	if quirks.UserAgent != nil || quirks.DisableHTTP2 != nil || quirks.Cookie != nil || quirks.FetchViaCurl != nil {
		t.Fatalf("Expected no quirks for a non-matching feed, got %+v", quirks)
	}
}

func TestApplyFeedQuirksOverridesModelFields(t *testing.T) {
	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"feed_id": 358}, "quirks": {"crawler": true, "user_agent": "Model Agent", "proxy_url": "http://127.0.0.1:8888"}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	configureFeedQuirksOptions(t)

	feed := &model.Feed{ID: 358, FeedURL: "https://www.bleepingcomputer.com/feed/"}
	ApplyFeedQuirks(feed)

	if !feed.Crawler {
		t.Fatal("Expected the crawler quirk to override the feed model")
	}
	if feed.UserAgent != "Model Agent" {
		t.Fatalf("Expected the user agent quirk to override the feed model, got %q", feed.UserAgent)
	}
	if feed.ProxyURL != "http://127.0.0.1:8888" {
		t.Fatalf("Expected the proxy URL quirk to override the feed model, got %q", feed.ProxyURL)
	}

	otherFeed := &model.Feed{ID: 1, FeedURL: "https://example.org/feed.xml"}
	ApplyFeedQuirks(otherFeed)
	if otherFeed.Crawler || otherFeed.UserAgent != "" || otherFeed.ProxyURL != "" {
		t.Fatalf("Expected no quirks on a non-matching feed, got %+v", otherFeed)
	}
}

func TestFeedQuirksUserAgentReachesTheRequest(t *testing.T) {
	var recordedUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recordedUserAgent = r.UserAgent()
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test</title></channel></rss>`))
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"host": "`+serverURL.Hostname()+`"}, "quirks": {"user_agent": "Quirk Agent/1.0"}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	configureFeedQuirksOptions(t)

	builder := NewRequestBuilder().WithUserAgent("", "Default Agent/1.0")
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if recordedUserAgent != "Quirk Agent/1.0" {
		t.Fatalf("Expected the quirk user agent to reach the request, got %q", recordedUserAgent)
	}
}

func TestExecuteRequestFetchesRuleMatchedFeedViaCurlFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl stub is a shell script")
	}

	markerPath := writeCurlStub(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html><title>Go response</title></html>"))
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"host": "`+serverURL.Hostname()+`"}, "quirks": {"fetch_via_curl": true}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	configureFeedQuirksOptions(t)

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("Expected the curl stub to be invoked for a fetch_via_curl rule: %v", err)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read fetch-via-curl response body: %v", err)
	}
	if !strings.Contains(string(body), "<rss") {
		t.Fatalf("Expected an RSS body from the fetch-via-curl fetch, got %q", string(body))
	}
}

func TestExecuteRequestIgnoresUnmatchedFeedForFetchViaCurl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl stub is a shell script")
	}

	markerPath := writeCurlStub(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html><title>Go response</title></html>"))
	}))
	defer server.Close()

	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"host": "www.bleepingcomputer.com"}, "quirks": {"fetch_via_curl": true}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	configureFeedQuirksOptions(t)

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatal("Expected the curl stub not to be invoked for an unmatched feed")
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read response body: %v", err)
	}
	if !strings.Contains(string(body), "Go response") {
		t.Fatalf("Expected the Go fetcher response, got %q", string(body))
	}
}
