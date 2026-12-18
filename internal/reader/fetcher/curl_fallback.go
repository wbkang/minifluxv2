// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"miniflux.app/v2/internal/urllib"
)

// curlFallbackUserAgent is the User-Agent sent on the curl fallback path.
// It is deliberately truncated: measured against bleepingcomputer.com, a
// full Chrome User-Agent string gets a Cloudflare challenge (the claimed
// browser build does not match the curl TLS/HTTP fingerprint), while this
// generic browser prefix returns the feed. The application User-Agent must
// not be reused here either, since it is part of what was challenged.
const curlFallbackUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36"

// curlBinary is the curl executable used by the fallback. It is a variable
// so tests can substitute a stub. curl is a runtime dependency of this
// fallback only; the normal fetcher does not need it.
var curlBinary = "curl"

// executeCurlFallback retries a Cloudflare-challenged request with the curl
// command-line tool and converts a successful result back into an
// *http.Response for the normal parsing path. The second return value is
// false when curl also fails or does not return a usable response, in which
// case the caller keeps the original Cloudflare response and error.
//
// Conditional headers (If-None-Match / If-Modified-Since) are forwarded, and
// a 304 answer from curl is passed through, so ETag/Last-Modified handling
// works on this path as well.
//
// Unlike the Go transport, curl does not benefit from the dialer-level
// private-network check. As a partial guard, when private networks are
// disallowed the fallback refuses to run if the request host resolves to a
// non-public address, unless the caller passes the allow_private_networks
// quirk permission for a request inside that quirk's destination bound.
// Redirect targets are not pre-checked.
func (r *RequestBuilder) executeCurlFallback(originalRequest *http.Request, proxyURL *url.URL, allowPrivateNetworks bool) (*http.Response, bool) {
	requestURL := originalRequest.URL
	if requestURL.Scheme != "http" && requestURL.Scheme != "https" {
		return nil, false
	}

	if !allowPrivateNetworks && !hostResolvesToPublicAddresses(requestURL.Hostname()) {
		slog.Debug("Skipping curl fallback for a host that does not resolve to public addresses",
			slog.String("request_url", requestURL.String()))
		return nil, false
	}

	tmpDir, err := os.MkdirTemp("", "miniflux-curl-fallback-*")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(tmpDir)

	bodyPath := filepath.Join(tmpDir, "body")
	headersPath := filepath.Join(tmpDir, "headers")

	timeout := r.clientTimeout
	if timeout <= 0 {
		timeout = defaultHTTPClientTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	args := []string{
		"-sS",
		"--max-time", strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64),
		"--proto", "=http,https",
		"--proto-redir", "=http,https",
		"--compressed",
	}
	if !r.withoutRedirects {
		args = append(args, "-L")
	}
	if r.ignoreTLSErrors {
		args = append(args, "--insecure")
	}
	if r.disableHTTP2 {
		args = append(args, "--http1.1")
	}
	if proxyURL != nil {
		args = append(args, "--proxy", proxyURL.String())
	}

	acceptHeader := r.headers.Get("Accept")
	if acceptHeader == "" {
		acceptHeader = defaultAcceptHeader
	}

	forwardedHeaders := [][2]string{
		{"User-Agent", curlFallbackUserAgent},
		{"Accept", acceptHeader},
		{"If-None-Match", r.headers.Get("If-None-Match")},
		{"If-Modified-Since", r.headers.Get("If-Modified-Since")},
		{"Authorization", r.headers.Get("Authorization")},
	}
	if r.cookie != "" && isSameSite(requestURL.Hostname(), r.cookieSiteHost) {
		forwardedHeaders = append(forwardedHeaders, [2]string{"Cookie", r.cookie})
	}
	for _, header := range forwardedHeaders {
		if header[1] != "" {
			args = append(args, "-H", header[0]+": "+header[1])
		}
	}

	args = append(args, "-o", bodyPath, "-D", headersPath, "-w", "%{http_code}\n%{url_effective}", requestURL.String())

	cmd := exec.CommandContext(ctx, curlBinary, args...)
	var stdoutBuffer, stderrBuffer bytes.Buffer
	cmd.Stdout = &stdoutBuffer
	cmd.Stderr = &stderrBuffer
	if err := cmd.Run(); err != nil {
		slog.Debug("curl fallback failed",
			slog.String("request_url", requestURL.String()),
			slog.Any("error", err),
			slog.String("stderr", strings.TrimSpace(stderrBuffer.String())))
		return nil, false
	}

	metadataLines := strings.Split(strings.TrimRight(stdoutBuffer.String(), "\n"), "\n")
	if len(metadataLines) != 2 {
		return nil, false
	}

	statusCode, err := strconv.Atoi(strings.TrimSpace(metadataLines[0]))
	if err != nil {
		return nil, false
	}
	if statusCode != http.StatusOK && statusCode != http.StatusNotModified {
		return nil, false
	}

	body, err := os.ReadFile(bodyPath)
	if err != nil {
		// curl does not write the -o body file at all for a 304 response.
		// A 304 has no body by definition, so treat the missing file as an
		// empty body instead of giving up on the fallback.
		if statusCode == http.StatusNotModified && os.IsNotExist(err) {
			body = []byte{}
		} else {
			return nil, false
		}
	}
	if statusCode == http.StatusOK && len(body) == 0 {
		return nil, false
	}

	effectiveRequest := originalRequest
	if effectiveURL, err := url.Parse(strings.TrimSpace(metadataLines[1])); err == nil {
		clone := *originalRequest
		clone.URL = effectiveURL
		effectiveRequest = &clone
	}

	slog.Debug("curl fallback succeeded",
		slog.String("request_url", requestURL.String()),
		slog.String("effective_url", effectiveRequest.URL.String()),
		slog.Int("status_code", statusCode))

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		StatusCode:    statusCode,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        parseCurlDumpHeaders(headersPath),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       effectiveRequest,
	}, true
}

// hostResolvesToPublicAddresses reports whether every address the host
// resolves to is a public address.
func hostResolvesToPublicAddresses(hostname string) bool {
	if ip := net.ParseIP(hostname); ip != nil {
		return !urllib.IsNonPublicIP(ip)
	}

	ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", hostname)
	if err != nil || len(ips) == 0 {
		return false
	}

	for _, ip := range ips {
		if urllib.IsNonPublicIP(ip) {
			return false
		}
	}

	return true
}

// parseCurlDumpHeaders parses the last header block of a curl -D dump file.
// Hop-by-hop headers and Content-Length are dropped: curl has already
// de-chunked and decompressed the body, and the synthesized response carries
// its own length.
func parseCurlDumpHeaders(headersPath string) http.Header {
	headers := make(http.Header)

	raw, err := os.ReadFile(headersPath)
	if err != nil {
		return headers
	}

	blocks := strings.Split(string(raw), "\r\n\r\n")
	for i := len(blocks) - 1; i >= 0; i-- {
		block := strings.Trim(blocks[i], "\r\n")
		if block == "" {
			continue
		}

		for _, line := range strings.Split(block, "\r\n")[1:] {
			name, value, found := strings.Cut(line, ":")
			if !found {
				continue
			}

			switch strings.ToLower(strings.TrimSpace(name)) {
			case "transfer-encoding", "content-length", "content-encoding", "connection":
				continue
			}

			headers.Add(strings.TrimSpace(name), strings.TrimSpace(value))
		}

		break
	}

	return headers
}
