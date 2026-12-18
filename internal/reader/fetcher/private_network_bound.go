// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"miniflux.app/v2/internal/urllib"
)

// privateNetworkBound is the destination bound of the allow_private_networks
// feed quirk (see feed_quirks.go). The quirk does not open private networks
// in general: it allows private-network connections only to one destination,
// the origin (scheme, host, port) and path subtree of the feed's own feed
// URL. The bound is enforced at two levels so it holds for a whole redirect
// chain:
//
//   - URL level: when a request starts inside the bound, every redirect
//     target must also be inside it (validateRedirect, wired into the HTTP
//     client's CheckRedirect). A redirect target outside the bound is
//     refused even when it points at a public address.
//   - Dial level: the dialer's Control callback keeps refusing non-public
//     IPs except the exact addresses the bound host resolves to, on the
//     bound port. A redirect to a different private address (another host,
//     or the same host on another port) never reaches the network.
//
// Requests to public addresses outside the bound are unaffected: the quirk
// only adds the one bound destination, it does not confine the feed to it.
type privateNetworkBound struct {
	scheme string
	host   string // Lowercase hostname, or the canonical form for IP literals.
	port   string // Effective port: the explicit one, or the scheme default.
	dir    string // Directory part of the feed URL path, e.g. "/feeds/".
	path   string // Full path of the feed URL.
	ips    []net.IP
}

// newPrivateNetworkBound builds the bound of a feed URL. It returns nil when
// the URL cannot serve as a bound (unparseable, not HTTP(S), no host). The
// bound host is resolved once, here, so the dial check can compare the
// resolved dial address against the addresses the host resolved to at the
// start of the fetch; a DNS answer that changes mid-fetch to point at a
// different private address is refused.
func newPrivateNetworkBound(rawURL string) *privateNetworkBound {
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Host == "" {
		return nil
	}

	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}

	host := strings.ToLower(parsedURL.Hostname())
	port := parsedURL.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	path := parsedURL.Path
	if path == "" {
		path = "/"
	}
	dir := path[:strings.LastIndex(path, "/")+1]

	bound := &privateNetworkBound{scheme: scheme, host: host, port: port, dir: dir, path: path}

	if ip := net.ParseIP(host); ip != nil {
		bound.host = ip.String()
		bound.ips = []net.IP{ip}
	} else if ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", host); err == nil {
		bound.ips = ips
	}

	return bound
}

// allowsURL reports whether a request URL stays within the bound: same
// scheme, same host, same effective port, and a path equal to the feed
// URL's path or under its directory.
func (b *privateNetworkBound) allowsURL(requestURL *url.URL) bool {
	if requestURL == nil || !strings.EqualFold(requestURL.Scheme, b.scheme) {
		return false
	}

	requestHost := strings.ToLower(requestURL.Hostname())
	if boundIP := net.ParseIP(b.host); boundIP != nil {
		requestIP := net.ParseIP(requestHost)
		if requestIP == nil || !requestIP.Equal(boundIP) {
			return false
		}
	} else if requestHost != b.host {
		return false
	}

	requestPort := requestURL.Port()
	if requestPort == "" {
		if strings.EqualFold(requestURL.Scheme, "https") {
			requestPort = "443"
		} else {
			requestPort = "80"
		}
	}
	if requestPort != b.port {
		return false
	}

	requestPath := requestURL.Path
	if requestPath == "" {
		requestPath = "/"
	}

	return requestPath == b.path || strings.HasPrefix(requestPath, b.dir)
}

// allowsDialAddress reports whether connecting to the given resolved IP on
// the given port is connecting to the bound destination.
func (b *privateNetworkBound) allowsDialAddress(ip net.IP, port string) bool {
	if port != b.port {
		return false
	}

	for _, boundIP := range b.ips {
		if boundIP.Equal(ip) {
			return true
		}
	}

	return false
}

// validateRedirect enforces the bound on one redirect target. When the
// initial request was inside the bound, the whole chain must stay inside
// it. When it started outside (a public page fetched with the same
// builder), only a jump to a non-public IP literal outside the bound is
// refused here; hostnames are left to the dial check, which admits
// non-public addresses of the bound destination only.
func (b *privateNetworkBound) validateRedirect(initialURL, targetURL *url.URL) error {
	if b.allowsURL(initialURL) {
		if !b.allowsURL(targetURL) {
			return fmt.Errorf("%w: redirect to %q leaves the destination bound of the allow_private_networks quirk", ErrPrivateNetworkHost, targetURL)
		}
		return nil
	}

	if ip := net.ParseIP(targetURL.Hostname()); ip != nil && urllib.IsNonPublicIP(ip) && !b.allowsURL(targetURL) {
		return fmt.Errorf("%w: redirect to %q is outside the destination bound of the allow_private_networks quirk", ErrPrivateNetworkHost, targetURL)
	}

	return nil
}
