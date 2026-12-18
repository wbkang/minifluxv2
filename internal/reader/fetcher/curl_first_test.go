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
)

// configureFetchViaCurlOptions parses test options from the environment
// (including FETCH_VIA_CURL_CONFIG_FILE) and resets the curl-first cache.
func configureFetchViaCurlOptions(t *testing.T) {
	t.Helper()

	configParser := config.NewConfigParser()
	parsedOptions, err := configParser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to configure test options: %v", err)
	}

	previousOptions := config.Opts
	config.Opts = parsedOptions
	t.Cleanup(func() { config.Opts = previousOptions })

	curlFirstCacheMutex.Lock()
	curlFirstCachePath = ""
	curlFirstCacheModTime = nil
	curlFirstCacheConfig = nil
	curlFirstCacheMutex.Unlock()
}

func writeCurlFirstConfigFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fetch-via-curl.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("Unable to write curl-first config file: %v", err)
	}
	return path
}

func TestFetchViaCurlFirstWithMissingConfigFile(t *testing.T) {
	t.Setenv("FETCH_VIA_CURL_CONFIG_FILE", filepath.Join(t.TempDir(), "does-not-exist.json"))
	configureFetchViaCurlOptions(t)

	requestURL, _ := url.Parse("https://www.bleepingcomputer.com/feed/")
	if fetchViaCurlFirst(requestURL) {
		t.Fatal("Expected no curl-first match when the config file is missing")
	}
}

func TestFetchViaCurlFirstWithMalformedConfigFile(t *testing.T) {
	path := writeCurlFirstConfigFile(t, "{not json")
	t.Setenv("FETCH_VIA_CURL_CONFIG_FILE", path)
	configureFetchViaCurlOptions(t)

	requestURL, _ := url.Parse("https://www.bleepingcomputer.com/feed/")
	if fetchViaCurlFirst(requestURL) {
		t.Fatal("Expected no curl-first match when the config file is malformed")
	}
}

func TestFetchViaCurlFirstMatching(t *testing.T) {
	path := writeCurlFirstConfigFile(t, `{"hosts": ["www.bleepingcomputer.com"], "feed_urls": ["https://example.org/feeds/"]}`)
	t.Setenv("FETCH_VIA_CURL_CONFIG_FILE", path)
	configureFetchViaCurlOptions(t)

	scenarios := []struct {
		requestURL string
		expected   bool
	}{
		{"https://www.bleepingcomputer.com/feed/", true},
		{"http://www.bleepingcomputer.com/feed/", true},
		{"https://example.org/feeds/tech.xml", true},
		{"https://example.org/other.xml", false},
		{"https://www.example.com/feed/", false},
	}

	for _, scenario := range scenarios {
		requestURL, _ := url.Parse(scenario.requestURL)
		if result := fetchViaCurlFirst(requestURL); result != scenario.expected {
			t.Errorf("Expected fetchViaCurlFirst(%q) to be %v, got %v", scenario.requestURL, scenario.expected, result)
		}
	}
}

func TestExecuteRequestFetchesListedHostViaCurlFirst(t *testing.T) {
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
	path := writeCurlFirstConfigFile(t, `{"hosts": ["`+serverURL.Hostname()+`"]}`)
	t.Setenv("FETCH_VIA_CURL_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	configureFetchViaCurlOptions(t)

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("Expected the curl stub to be invoked for a listed host: %v", err)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read curl-first response body: %v", err)
	}
	if !strings.Contains(string(body), "<rss") {
		t.Fatalf("Expected an RSS body from the curl-first fetch, got %q", string(body))
	}
}

func TestExecuteRequestIgnoresUnlistedHostForCurlFirst(t *testing.T) {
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

	path := writeCurlFirstConfigFile(t, `{"hosts": ["www.bleepingcomputer.com"]}`)
	t.Setenv("FETCH_VIA_CURL_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	configureFetchViaCurlOptions(t)

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatal("Expected the curl stub not to be invoked for an unlisted host")
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read response body: %v", err)
	}
	if !strings.Contains(string(body), "Go response") {
		t.Fatalf("Expected the Go fetcher response, got %q", string(body))
	}
}
