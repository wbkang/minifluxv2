// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeCurlStub installs a fake curl executable that records its invocation
// in a marker file and answers with a canned RSS feed, emulating the subset
// of the curl command line the fallback uses (-o, -D and -w).
func writeCurlStub(t *testing.T) string {
	t.Helper()

	stubPath := filepath.Join(t.TempDir(), "curl-stub")
	markerPath := filepath.Join(t.TempDir(), "curl-invoked")
	t.Setenv("CURL_STUB_MARKER", markerPath)

	script := `#!/bin/sh
touch "$CURL_STUB_MARKER"
out=""
dump=""
request_url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -D) dump="$2"; shift 2 ;;
    -w) shift 2 ;;
    --max-time|--proxy) shift 2 ;;
    -*) shift ;;
    *) request_url="$1"; shift ;;
  esac
done
printf '%s' '<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Stub Feed</title></channel></rss>' > "$out"
printf 'HTTP/1.1 200 OK\r\nContent-Type: application/rss+xml; charset=utf-8\r\nETag: "stub-etag"\r\n\r\n' > "$dump"
printf '200\n%s' "$request_url"
`
	if err := os.WriteFile(stubPath, []byte(script), 0o755); err != nil {
		t.Fatalf("Unable to write curl stub: %v", err)
	}

	originalCurlBinary := curlBinary
	curlBinary = stubPath
	t.Cleanup(func() { curlBinary = originalCurlBinary })

	return markerPath
}

func TestExecuteRequestFallsBackToCurlOnCloudflareChallenge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl stub is a shell script")
	}

	markerPath := writeCurlStub(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("cf-mitigated", "challenge")
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("<html><title>Just a moment...</title></html>"))
	}))
	defer server.Close()

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("Expected the curl stub to be invoked: %v", err)
	}

	if response.StatusCode != http.StatusOK {
		t.Fatalf("Expected status code %d, got %d", http.StatusOK, response.StatusCode)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read fallback response body: %v", err)
	}
	if !strings.Contains(string(body), "<rss") {
		t.Fatalf("Expected an RSS body from the curl fallback, got %q", string(body))
	}

	responseHandler := NewResponseHandler(response, nil)
	if localizedError := responseHandler.LocalizedError(); localizedError != nil {
		t.Fatalf("Expected no localized error after a successful fallback, got %v", localizedError)
	}
	if etag := responseHandler.ETag(); etag != `"stub-etag"` {
		t.Fatalf("Expected the ETag header to survive the fallback, got %q", etag)
	}
	if effectiveURL := responseHandler.EffectiveURL(); effectiveURL != server.URL {
		t.Fatalf("Expected effective URL %q, got %q", server.URL, effectiveURL)
	}
}

func TestExecuteRequestDoesNotFallBackToCurlOnPlainForbiddenResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl stub is a shell script")
	}

	markerPath := writeCurlStub(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("<html><title>Forbidden</title></html>"))
	}))
	defer server.Close()

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("Expected status code %d, got %d", http.StatusForbidden, response.StatusCode)
	}

	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatal("Expected the curl stub not to be invoked for a plain 403 response")
	}
}

// writeCurlStubNotModified installs a fake curl executable that answers
// with a 304 status and, like real curl, does not write the -o body file
// at all for a 304 response.
func writeCurlStubNotModified(t *testing.T) string {
	t.Helper()

	stubPath := filepath.Join(t.TempDir(), "curl-stub-304")
	markerPath := filepath.Join(t.TempDir(), "curl-invoked-304")
	t.Setenv("CURL_STUB_MARKER", markerPath)

	script := `#!/bin/sh
touch "$CURL_STUB_MARKER"
dump=""
request_url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) shift 2 ;;
    -D) dump="$2"; shift 2 ;;
    -w) shift 2 ;;
    --max-time|--proxy) shift 2 ;;
    -*) shift ;;
    *) request_url="$1"; shift ;;
  esac
done
printf 'HTTP/1.1 304 Not Modified\r\nETag: "stub-etag"\r\n\r\n' > "$dump"
printf '304\n%s' "$request_url"
`
	if err := os.WriteFile(stubPath, []byte(script), 0o755); err != nil {
		t.Fatalf("Unable to write curl stub: %v", err)
	}

	originalCurlBinary := curlBinary
	curlBinary = stubPath
	t.Cleanup(func() { curlBinary = originalCurlBinary })

	return markerPath
}

func TestExecuteRequestFallsBackToCurlOnCloudflareChallengeWithNotModifiedResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl stub is a shell script")
	}

	markerPath := writeCurlStubNotModified(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("cf-mitigated", "challenge")
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("<html><title>Just a moment...</title></html>"))
	}))
	defer server.Close()

	builder := NewRequestBuilder()
	response, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer response.Body.Close()

	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("Expected the curl stub to be invoked: %v", err)
	}

	if response.StatusCode != http.StatusNotModified {
		t.Fatalf("Expected status code %d, got %d", http.StatusNotModified, response.StatusCode)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Unable to read fallback response body: %v", err)
	}
	if len(body) != 0 {
		t.Fatalf("Expected an empty body for a 304 fallback response, got %q", string(body))
	}

	responseHandler := NewResponseHandler(response, nil)
	if etag := responseHandler.ETag(); etag != `"stub-etag"` {
		t.Fatalf("Expected the ETag header to survive the 304 fallback, got %q", etag)
	}
}
