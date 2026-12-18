// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// configureAllowPrivateNetworksQuirk installs a quirks config with a single
// feed_id rule granting allow_private_networks, with the global
// FETCHER_ALLOW_PRIVATE_NETWORKS option off.
func configureAllowPrivateNetworksQuirk(t *testing.T, feedID int64) {
	t.Helper()

	path := writeFeedQuirksConfigFile(t, `{"rules": [
		{"match": {"feed_id": `+strconv.FormatInt(feedID, 10)+`}, "quirks": {"allow_private_networks": true}}
	]}`)
	t.Setenv("FEED_QUIRKS_CONFIG_FILE", path)
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "0")
	configureFeedQuirksOptions(t)
}

// Acceptance (a): with the quirk active and the global option off, a fetch
// of the feed's own private destination succeeds.
func TestAllowPrivateNetworksQuirkFetchesBoundDestination(t *testing.T) {
	configureAllowPrivateNetworksQuirk(t, 999)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<rss/>"))
	}))
	defer server.Close()

	feedURL := server.URL + "/feeds/test.xml"
	builder := NewRequestBuilder()
	resp, err := builder.
		WithFeedIdentity(999, feedURL).
		WithTimeout(10 * time.Second).
		ExecuteRequest(feedURL)
	if err != nil {
		t.Fatalf("Expected the bound private destination to be fetched, got %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected status 200, got %d", resp.StatusCode)
	}
}

// Acceptance (b): a private destination that is not the feed's bound
// destination is refused, even with the quirk active for the feed.
func TestAllowPrivateNetworksQuirkRefusesOtherPrivateDestination(t *testing.T) {
	configureAllowPrivateNetworksQuirk(t, 999)

	boundServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer boundServer.Close()

	otherServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer otherServer.Close()

	// The builder's feed lives on boundServer; the request goes to a
	// different private destination (same host, different port).
	builder := NewRequestBuilder()
	_, err := builder.
		WithFeedIdentity(999, boundServer.URL+"/feeds/test.xml").
		WithTimeout(10 * time.Second).
		ExecuteRequest(otherServer.URL + "/feeds/test.xml")
	if err == nil {
		t.Fatal("Expected a private destination outside the bound to be rejected")
	}

	if !strings.Contains(err.Error(), "refusing to access private network host") {
		t.Fatalf("Unexpected error for out-of-bound private request: %v", err)
	}
}

// Acceptance (c): a redirect from the bound destination to a different
// private address is refused.
func TestAllowPrivateNetworksQuirkRefusesRedirectOutsideBound(t *testing.T) {
	configureAllowPrivateNetworksQuirk(t, 999)

	otherServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer otherServer.Close()

	boundServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherServer.URL+"/feeds/test.xml", http.StatusFound)
	}))
	defer boundServer.Close()

	feedURL := boundServer.URL + "/feeds/test.xml"
	builder := NewRequestBuilder()
	resp, err := builder.
		WithFeedIdentity(999, feedURL).
		WithTimeout(10 * time.Second).
		ExecuteRequest(feedURL)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("Expected a redirect outside the bound to be rejected")
	}

	if !strings.Contains(err.Error(), "refusing to access private network host") {
		t.Fatalf("Unexpected error for out-of-bound redirect: %v", err)
	}
}

// A redirect that stays inside the bound (same origin, path under the feed
// URL's directory) is followed normally.
func TestAllowPrivateNetworksQuirkFollowsRedirectInsideBound(t *testing.T) {
	configureAllowPrivateNetworksQuirk(t, 999)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/feeds/test.xml" {
			http.Redirect(w, r, "/feeds/real.xml", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<rss/>"))
	}))
	defer server.Close()

	feedURL := server.URL + "/feeds/test.xml"
	builder := NewRequestBuilder()
	resp, err := builder.
		WithFeedIdentity(999, feedURL).
		WithTimeout(10 * time.Second).
		ExecuteRequest(feedURL)
	if err != nil {
		t.Fatalf("Expected a redirect inside the bound to be followed, got %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<rss/>") {
		t.Fatalf("Expected the redirected feed body, got status %d and body %q", resp.StatusCode, body)
	}
}

// Acceptance (d): with a quirks config present but no rule matching the
// feed, a private destination is refused exactly as upstream refuses it.
func TestAllowPrivateNetworksQuirkAbsentRefusesPrivateDestination(t *testing.T) {
	configureAllowPrivateNetworksQuirk(t, 999)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Feed 4242 matches no rule, so it gets no quirk.
	builder := NewRequestBuilder()
	_, err := builder.
		WithFeedIdentity(4242, server.URL+"/feeds/test.xml").
		WithTimeout(10 * time.Second).
		ExecuteRequest(server.URL + "/feeds/test.xml")
	if err == nil {
		t.Fatal("Expected a private request without the quirk to be rejected")
	}

	if !strings.Contains(err.Error(), "refusing to access private network host") {
		t.Fatalf("Unexpected error for private request without the quirk: %v", err)
	}
}
