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
	"miniflux.app/v2/internal/model"
)

// This file implements a local-fork option: an optional JSON config file
// (config option FEED_QUIRKS_CONFIG_FILE) holding per-feed fetch quirks.
// It is a general config override, not a single-purpose list: each rule
// matches a feed by identity and maps to a quirks object whose keys mirror
// the per-feed fetch settings stored in the database, plus fetch_via_curl.
// Matched quirks override the feed's database settings for that fetch.
//
// File format:
//
//	{
//	  "rules": [
//	    {"match": {"host": "www.bleepingcomputer.com"},
//	     "quirks": {"fetch_via_curl": true}},
//	    {"match": {"feed_id": 293},
//	     "quirks": {"user_agent": "Some Agent", "disable_http2": true}}
//	  ]
//	}
//
// A rule matches when ALL of its present match keys match:
//   - "feed_id": the feed's database ID (builders that know their feed
//     declare it with WithFeed or WithFeedIdentity; other fetches have no
//     feed ID and cannot match this key),
//   - "host": the hostname of the feed URL or of the request URL
//     (case-insensitive),
//   - "feed_url_prefix": a prefix of the feed URL or of the request URL.
//
// Precedence: rules are evaluated in file order and merged per key, so a
// later matching rule overrides an earlier one key by key. A broad host
// rule can set defaults and a specific feed_id rule can refine them.
//
// One key does not mirror a database setting: "allow_private_networks"
// relaxes the fetcher's private-network refusal for a single destination
// only, the origin and path subtree of the feed's own feed URL (see
// private_network_bound.go). It exists so a feed served by a local
// producer (for example an RSS adapter on 127.0.0.1) can be fetched
// without enabling FETCHER_ALLOW_PRIVATE_NETWORKS for every feed.
//
// To add a new quirk key: add a pointer field to feedQuirks with its JSON
// name (a pointer distinguishes "not set" from an explicit false/empty
// value, which the per-key merge and the database override both rely on),
// then apply it in applyFeedQuirks for request-level settings and/or in
// ApplyFeedQuirks for settings consumed from the feed model (currently
// crawler). That is the whole change; matching and loading are generic.
//
// The quirks deliberately live in a JSON file, not in the database: the
// metadata is tiny, and keeping it out of the schema leaves the upstream
// database schema completely unchanged.
//
// The file is re-read whenever its modification time changes (checked on
// each fetch), so editing it takes effect without restarting Miniflux.
// When the option is unset, or the file is missing or malformed, no
// quirks apply and the fetcher behaves exactly as upstream plus the
// Cloudflare-challenge curl fallback.

// feedQuirks is one rule's quirks object. Every field is a pointer so an
// absent key can be told apart from an explicit zero value.
type feedQuirks struct {
	FetchViaCurl         *bool   `json:"fetch_via_curl"`
	UserAgent            *string `json:"user_agent"`
	Cookie               *string `json:"cookie"`
	DisableHTTP2         *bool   `json:"disable_http2"`
	Crawler              *bool   `json:"crawler"`
	FetchViaProxy        *bool   `json:"fetch_via_proxy"`
	ProxyURL             *string `json:"proxy_url"`
	AllowPrivateNetworks *bool   `json:"allow_private_networks"`
}

// merge folds other into q, key by key: every key set in other wins.
func (q *feedQuirks) merge(other feedQuirks) {
	if other.FetchViaCurl != nil {
		q.FetchViaCurl = other.FetchViaCurl
	}
	if other.UserAgent != nil {
		q.UserAgent = other.UserAgent
	}
	if other.Cookie != nil {
		q.Cookie = other.Cookie
	}
	if other.DisableHTTP2 != nil {
		q.DisableHTTP2 = other.DisableHTTP2
	}
	if other.Crawler != nil {
		q.Crawler = other.Crawler
	}
	if other.FetchViaProxy != nil {
		q.FetchViaProxy = other.FetchViaProxy
	}
	if other.ProxyURL != nil {
		q.ProxyURL = other.ProxyURL
	}
	if other.AllowPrivateNetworks != nil {
		q.AllowPrivateNetworks = other.AllowPrivateNetworks
	}
}

// feedQuirkMatch is one rule's match object. Present keys must all match.
type feedQuirkMatch struct {
	FeedID        *int64 `json:"feed_id"`
	Host          string `json:"host"`
	FeedURLPrefix string `json:"feed_url_prefix"`
}

func (m feedQuirkMatch) matches(feedID int64, feedURL string, requestURL *url.URL) bool {
	if m.FeedID != nil && *m.FeedID != feedID {
		return false
	}

	if host := strings.TrimSpace(m.Host); host != "" {
		hostMatches := false
		if requestURL != nil && strings.EqualFold(requestURL.Hostname(), host) {
			hostMatches = true
		}
		if !hostMatches && feedURL != "" {
			if parsedFeedURL, err := url.Parse(feedURL); err == nil && strings.EqualFold(parsedFeedURL.Hostname(), host) {
				hostMatches = true
			}
		}
		if !hostMatches {
			return false
		}
	}

	if prefix := strings.TrimSpace(m.FeedURLPrefix); prefix != "" {
		prefixMatches := strings.HasPrefix(feedURL, prefix)
		if !prefixMatches && requestURL != nil {
			prefixMatches = strings.HasPrefix(requestURL.String(), prefix)
		}
		if !prefixMatches {
			return false
		}
	}

	return true
}

// feedQuirkRule is one entry of the config file's "rules" list.
type feedQuirkRule struct {
	Match  feedQuirkMatch `json:"match"`
	Quirks feedQuirks     `json:"quirks"`
}

// feedQuirksConfig is the parsed content of the JSON config file.
type feedQuirksConfig struct {
	Rules []feedQuirkRule `json:"rules"`
}

// quirksFor returns the merged quirks of every rule matching the given
// feed identity, in file order (later rules override earlier ones per
// key). It returns the zero value when nothing matches.
func (c *feedQuirksConfig) quirksFor(feedID int64, feedURL string, requestURL *url.URL) feedQuirks {
	var merged feedQuirks
	if c == nil {
		return merged
	}

	for _, rule := range c.Rules {
		if rule.Match.matches(feedID, feedURL, requestURL) {
			merged.merge(rule.Quirks)
		}
	}

	return merged
}

var (
	feedQuirksCacheMutex   sync.Mutex
	feedQuirksCachePath    string
	feedQuirksCacheModTime os.FileInfo
	feedQuirksCacheConfig  *feedQuirksConfig
)

// loadFeedQuirksConfig returns the current quirks config, or nil when the
// feature is disabled or the file cannot be used. The parsed result is
// cached and only reloaded when the file path or its modification time
// changes.
func loadFeedQuirksConfig() *feedQuirksConfig {
	if config.Opts == nil {
		return nil
	}

	path := strings.TrimSpace(config.Opts.FeedQuirksConfigFile())
	if path == "" {
		return nil
	}

	info, err := os.Stat(path)
	if err != nil {
		// Missing or unreadable file: feature disabled, not an error.
		return nil
	}

	feedQuirksCacheMutex.Lock()
	defer feedQuirksCacheMutex.Unlock()

	if feedQuirksCachePath == path && feedQuirksCacheModTime != nil && info.ModTime().Equal(feedQuirksCacheModTime.ModTime()) && info.Size() == feedQuirksCacheModTime.Size() {
		return feedQuirksCacheConfig
	}

	parsed := parseFeedQuirksConfigFile(path)
	feedQuirksCachePath = path
	feedQuirksCacheModTime = info
	feedQuirksCacheConfig = parsed
	return parsed
}

func parseFeedQuirksConfigFile(path string) *feedQuirksConfig {
	content, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("Unable to read the feed quirks config file, feed quirks disabled",
			slog.String("path", path),
			slog.Any("error", err))
		return nil
	}

	var parsed feedQuirksConfig
	if err := json.Unmarshal(content, &parsed); err != nil {
		slog.Warn("Unable to parse the feed quirks config file, feed quirks disabled",
			slog.String("path", path),
			slog.Any("error", err))
		return nil
	}

	return &parsed
}

// resolveFeedQuirks returns the merged quirks for one fetch, identified by
// feed ID and feed URL (either may be empty/zero when unknown) and by the
// URL actually being requested.
func resolveFeedQuirks(feedID int64, feedURL string, requestURL *url.URL) feedQuirks {
	return loadFeedQuirksConfig().quirksFor(feedID, feedURL, requestURL)
}

// ApplyFeedQuirks overrides a feed model's fetch settings with the quirks
// of every matching rule, so code that consumes settings from the model
// (the request builders built from it, and the crawler decision in the
// processor) sees the overridden values. fetch_via_curl has no feed model
// field; it is applied inside ExecuteRequest instead. Callers should
// invoke this before building requests from the feed and before acting on
// feed.Crawler.
func ApplyFeedQuirks(feed *model.Feed) {
	if feed == nil {
		return
	}

	parsedFeedURL, _ := url.Parse(feed.FeedURL)
	quirks := resolveFeedQuirks(feed.ID, feed.FeedURL, parsedFeedURL)

	if quirks.UserAgent != nil {
		feed.UserAgent = *quirks.UserAgent
	}
	if quirks.Cookie != nil {
		feed.Cookie = *quirks.Cookie
	}
	if quirks.DisableHTTP2 != nil {
		feed.DisableHTTP2 = *quirks.DisableHTTP2
	}
	if quirks.Crawler != nil {
		feed.Crawler = *quirks.Crawler
	}
	if quirks.FetchViaProxy != nil {
		feed.FetchViaProxy = *quirks.FetchViaProxy
	}
	if quirks.ProxyURL != nil {
		feed.ProxyURL = *quirks.ProxyURL
	}
}

// applyFeedQuirks applies the request-level quirks to this builder,
// overriding the settings the builder was configured with from the
// database. It runs at the start of ExecuteRequest, the single point
// every fetch goes through.
func (r *RequestBuilder) applyFeedQuirks(quirks feedQuirks) {
	if quirks.FetchViaCurl != nil {
		r.fetchViaCurl = *quirks.FetchViaCurl
	}
	if quirks.UserAgent != nil {
		userAgent := *quirks.UserAgent
		if userAgent == "" && config.Opts != nil {
			// An explicit empty user agent clears a database one back
			// to the application default.
			userAgent = config.Opts.HTTPClientUserAgent()
		}
		r.headers.Set("User-Agent", userAgent)
	}
	if quirks.Cookie != nil {
		r.cookie = *quirks.Cookie
		r.cookieSiteHost = ""
		if parsedFeedURL, err := url.Parse(r.feedURL); err == nil {
			r.cookieSiteHost = parsedFeedURL.Hostname()
		}
	}
	if quirks.DisableHTTP2 != nil {
		r.disableHTTP2 = *quirks.DisableHTTP2
	}
	if quirks.FetchViaProxy != nil {
		r.useClientProxy = *quirks.FetchViaProxy
	}
	if quirks.ProxyURL != nil {
		r.feedProxyURL = *quirks.ProxyURL
	}
	if quirks.AllowPrivateNetworks != nil {
		r.allowPrivateNetworks = *quirks.AllowPrivateNetworks
	}
}
