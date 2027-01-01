// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/protocol"
)

// Limits of a direct advertisement (docs/DIRECT.md).
const (
	MaxDirectEndpoints  = 8
	MaxDirectSubnets    = 16
	MaxDirectUsageItems = 512
)

// directInfo is a validated advertisement: the normalised wire form plus parsed subnets and endpoint hosts.
type directInfo struct {
	adv   protocol.Direct
	nets  []netip.Prefix
	hosts []netip.Addr // per endpoint; the zero Addr when the host is a name
}

func (d *directInfo) public() *protocol.Direct {
	if d == nil {
		return nil
	}
	c := protocol.Direct{Endpoints: append([]string(nil), d.adv.Endpoints...), CertSha256: d.adv.CertSha256,
		Subnets: append([]string(nil), d.adv.Subnets...)}
	return &c
}

// sanitizeDirect validates an advertisement. An empty endpoint list withdraws it (nil, nil).
func sanitizeDirect(in *protocol.Direct) (*directInfo, error) {
	if in == nil || len(in.Endpoints) == 0 {
		return nil, nil
	}
	if len(in.Endpoints) > MaxDirectEndpoints {
		return nil, fmt.Errorf("direct.endpoints: at most %d", MaxDirectEndpoints)
	}
	if len(in.Subnets) > MaxDirectSubnets {
		return nil, fmt.Errorf("direct.subnets: at most %d", MaxDirectSubnets)
	}
	cert := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(in.CertSha256), ":", ""))
	if !hex64.MatchString(cert) {
		return nil, errors.New("direct.certSha256: 64 hex characters (SHA-256 of the DER certificate)")
	}
	d := &directInfo{adv: protocol.Direct{CertSha256: cert}}
	seen := map[string]bool{}
	for i, e := range in.Endpoints {
		u, err := url.Parse(strings.TrimSpace(e))
		if err != nil || len(e) > 256 || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
			return nil, fmt.Errorf("direct.endpoints[%d]: want https://host[:port]", i)
		}
		norm := "https://" + u.Host
		if seen[norm] {
			continue
		}
		seen[norm] = true
		host, _ := netip.ParseAddr(u.Hostname())
		d.adv.Endpoints = append(d.adv.Endpoints, norm)
		d.hosts = append(d.hosts, host.Unmap())
	}
	for i, sn := range in.Subnets {
		p, err := netip.ParsePrefix(strings.TrimSpace(sn))
		if err != nil {
			return nil, fmt.Errorf("direct.subnets[%d]: not a CIDR prefix", i)
		}
		p = p.Masked()
		if (p.Addr().Is4() && p.Bits() < 16) || (p.Addr().Is6() && p.Bits() < 48) {
			return nil, fmt.Errorf("direct.subnets[%d]: too wide (IPv4 /16, IPv6 /48 at most)", i)
		}
		d.nets = append(d.nets, p)
		d.adv.Subnets = append(d.adv.Subnets, p.String())
	}
	return d, nil
}

// DirectNode is a node that can take direct connections for one model.
type DirectNode struct {
	Name     string
	RemoteIP string // the address its hub connection came from (the site's public IP behind NAT)
	Model    protocol.Model
	Direct   protocol.Direct
	Subnets  []netip.Prefix
	Hosts    []netip.Addr // per endpoint (zero for host names)
}

// DirectNodes lists routable nodes with a direct advertisement that offer model id (and version, when not empty)
// in a state other than "error", in the router's order.
func (m *Manager) DirectNodes(id, version string) []DirectNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []DirectNode
	for _, n := range m.candidatesLocked(id) {
		if n.direct == nil {
			continue
		}
		mo, _ := hasModel(n, id)
		if mo.State == "error" || (version != "" && mo.Version != version) {
			continue
		}
		out = append(out, DirectNode{Name: n.Name, RemoteIP: n.RemoteIP, Model: mo, Direct: *n.direct.public(),
			Subnets: append([]netip.Prefix(nil), n.direct.nets...), Hosts: append([]netip.Addr(nil), n.direct.hosts...)})
	}
	return out
}

// HasVersion reports whether a routable node offers id at version.
func (m *Manager) HasVersion(id, version string) (protocol.Model, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.candidatesLocked(id) {
		if mo, _ := hasModel(n, id); mo.Version == version {
			return mo, true
		}
	}
	return protocol.Model{}, false
}

// Broadcast sends frame to every WebSocket node; it returns how many got it at once (a busy link gets it later, Send).
func (m *Manager) Broadcast(ctx context.Context, frame []byte) int {
	ok := 0
	for _, n := range m.WSNodes() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := m.Send(ctx, n.Name, frame); err == nil {
			ok++
		}
		cancel()
	}
	return ok
}
