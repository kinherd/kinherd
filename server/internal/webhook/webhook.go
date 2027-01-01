// SPDX-License-Identifier: Apache-2.0

// Package webhook is the outgoing side of the hub's webhooks (budget alerts, events): it checks the URLs owners enter
// and never connects to an address that is not public, unless the caller allows it.
package webhook

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Validate accepts https URLs whose host resolves only to public addresses. allowPrivate (the
// alerts.allowPrivateWebhooks dev flag) also accepts http and private or loopback hosts.
func Validate(ctx context.Context, raw string, allowPrivate bool) error {
	if len(raw) > 2048 {
		return errors.New("at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return errors.New("not an absolute URL")
	}
	if u.User != nil {
		return errors.New("credentials in the URL are not allowed")
	}
	if u.Scheme != "https" && !(allowPrivate && u.Scheme == "http") {
		return errors.New("must use https")
	}
	if allowPrivate {
		return nil
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		if !PublicAddr(ip) {
			return errors.New("private, loopback and reserved addresses are not allowed")
		}
		return nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".home.arpa") || !strings.Contains(host, ".") {
		return errors.New("internal host names are not allowed")
	}
	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return errors.New("host does not resolve")
	}
	for _, a := range addrs {
		if !PublicAddr(a) {
			return errors.New("host resolves to a private, loopback or reserved address")
		}
	}
	return nil
}

// Client refuses, at connect time, any address that is not public (unless allowPrivate), so DNS changes
// after validation (rebinding) cannot reach internal services; it never follows redirects.
func Client(allowPrivate bool) *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		d.Control = func(network, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !PublicAddr(ap.Addr()) {
				return errors.New("webhook address not allowed")
			}
			return nil
		}
	}
	return &http.Client{Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 can reach IPv4 private space
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 inside one network
	netip.MustParsePrefix("2002::/16"),      // 6to4: holds an IPv4 address
	netip.MustParsePrefix("2001::/32"),      // Teredo: holds an IPv4 address
	netip.MustParsePrefix("::/96"),          // IPv4-compatible addresses
	netip.MustParsePrefix("fec0::/10"),      // site-local, the old private range
	netip.MustParsePrefix("2001:db8::/32"),
}

// PublicAddr reports whether ip is a globally routable unicast address (not loopback, private, link-local,
// multicast, unspecified or reserved).
func PublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("") // no prefix contains an address with a zone
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || !ip.IsGlobalUnicast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// ErrString is err without the request URL: *url.Error embeds the full webhook URL, whose path is a secret
// (Slack incoming webhooks), so only the underlying error is logged.
func ErrString(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// HostOf is the host of u, for log lines; "" when u is no URL.
func HostOf(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Host
	}
	return ""
}
