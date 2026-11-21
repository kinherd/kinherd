// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/lan"
)

// lanState is what the hub advertises on the LAN right now.
type lanState struct {
	urls        []string     // wss:// endpoints for welcomes (unless lan.urls overrides them)
	mdnsAddrs   []netip.Addr // A/AAAA of the mDNS announcement
	note        string       // why nothing (or only part) could be detected, for the log
	detected    []netip.Addr // this machine's own LAN addresses (the auto-mode LAN listener binds these)
	inContainer bool
}

// detectLANState finds the hub's LAN addresses: AIGW_HOST_ADDRS first (resolving host names), then the private
// addresses of this network namespace's interfaces (lan.Detect: none inside a container without host networking).
// lan.urls, when set, replaces the URLs but still feeds the mDNS addresses.
func detectLANState(cfg config.Config, port int) lanState {
	var st lanState
	ifs, _ := lan.SystemInterfaces()
	if !cfg.LAN.AllInterfaces {
		ifs = lan.PreferDefault(ifs, lan.DefaultRouteInterfaces())
	}
	st.inContainer = lan.InContainer()
	st.detected = lan.Detect(ifs, st.inContainer)
	if port == 0 {
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resolve := func(ctx context.Context, h string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	}
	host, bad := lan.HostAddrs(ctx, cfg.LAN.HostAddrs, resolve)
	if n := strings.TrimSpace(cfg.LAN.HostName); n != "" && len(host) == 0 {
		host, _ = lan.HostAddrs(ctx, []string{n}, resolve) // best effort: the host's name may be unknown to the LAN's DNS
	}
	inContainer, detected := st.inContainer, st.detected
	st.urls = lan.AllowedBy(lan.URLs(host, detected, port), cfg.LAN.AdvertisePrefixes)
	for _, h := range host {
		st.mdnsAddrs = appendAddr(st.mdnsAddrs, h.Addr)
	}
	for _, a := range detected {
		st.mdnsAddrs = appendAddr(st.mdnsAddrs, a)
	}
	if len(cfg.LAN.URLs) > 0 {
		st.urls = cfg.LAN.URLs
		for _, u := range cfg.LAN.URLs {
			if pu, err := url.Parse(u); err == nil {
				if a, err := netip.ParseAddr(pu.Hostname()); err == nil && lan.Private(a) {
					st.mdnsAddrs = appendAddr(st.mdnsAddrs, a)
				}
			}
		}
	}
	switch {
	case len(bad) > 0:
		st.note = "AIGW_HOST_ADDRS: ignored entries that are not usable LAN addresses: " + strings.Join(bad, ", ")
	case len(st.urls) == 0 && inContainer:
		st.note = "LAN-first: running in a container without host networking, so the host's LAN addresses are not visible; " +
			"nodes use the public URL. Use host networking (server/docker-compose.yml) or set AIGW_HOST_ADDRS to the host's LAN address"
	case len(st.urls) == 0:
		st.note = "LAN-first: no private LAN address found on this machine; nodes use the public URL"
	}
	return st
}

func appendAddr(l []netip.Addr, a netip.Addr) []netip.Addr {
	for _, x := range l {
		if x == a {
			return l
		}
	}
	return append(l, a)
}
