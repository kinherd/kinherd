// SPDX-License-Identifier: Apache-2.0

package lan

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"github.com/hashicorp/mdns"
)

// ServiceType is the hub's DNS-SD service type.
const ServiceType = "_aigw._tcp"

// Announcement is what the hub publishes over mDNS. It carries no secret: nodes only use it to find the hub (the
// pairing code/approval and the certificate pin still decide whom they trust).
type Announcement struct {
	Name      string       // hub name (the DNS-SD instance name)
	CertSHA   string       // the LAN certificate's SHA-256 (hex): the fingerprint the user confirms
	PublicURL string       // publicBase, may be ""
	Port      int          // LAN listener port
	Version   string       // hub version
	APIPort   int          // main listener port (pairing when there is no public URL), 0 = unknown
	APITLS    bool         // the main listener serves HTTPS
	Addrs     []netip.Addr // A/AAAA records of the service host
}

// TXT is the announcement's TXT record: v=1, name, fp (certificate SHA-256), id (its first 16 hex digits, the short
// form a user compares), pub (public URL), port (LAN listener), api (main listener port, for pairing without a
// public URL), apitls (1: the main listener serves HTTPS), ver. Values are truncated so each string stays under 255 bytes.
func (a Announcement) TXT() []string {
	short := a.CertSHA
	if len(short) > 16 {
		short = short[:16]
	}
	kv := [][2]string{{"v", "1"}, {"name", a.Name}, {"id", short}, {"fp", a.CertSHA}, {"pub", a.PublicURL},
		{"port", strconv.Itoa(a.Port)}, {"api", ""}, {"apitls", ""}, {"ver", a.Version}}
	if a.APIPort > 0 {
		kv[6][1] = strconv.Itoa(a.APIPort)
		if a.APITLS {
			kv[7][1] = "1"
		}
	}
	var out []string
	for _, p := range kv {
		if p[1] == "" {
			continue
		}
		s := p[0] + "=" + p[1]
		if len(s) > 255 {
			s = s[:255]
		}
		out = append(out, s)
	}
	return out
}

// InstanceName makes a DNS-SD instance label of the hub name: no dots (they would split the label), at most 63
// bytes, never empty.
func InstanceName(name string) string {
	n := strings.Map(func(r rune) rune {
		if r == '.' || r < 0x20 {
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	for len(n) > 63 {
		_, size := lastRune(n)
		n = n[:len(n)-size]
	}
	if n == "" {
		n = "aigw-hub"
	}
	return n
}

func lastRune(s string) (rune, int) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i]&0xC0 != 0x80 {
			return rune(s[i]), len(s) - i
		}
	}
	return 0, 1
}

// hostName is the SRV target: aigw-<first 8 hex of the fingerprint>.local. (its own name, so it never fights
// with the machine's avahi/mDNSResponder host name).
func (a Announcement) hostName() string {
	id := a.CertSHA
	if len(id) > 8 {
		id = id[:8]
	}
	if id == "" {
		id = "hub"
	}
	return "aigw-" + id + ".local."
}

// Announcer answers mDNS queries for the hub. Update replaces the announcement (addresses changed); Close stops.
type Announcer struct {
	mu  sync.Mutex
	srv *mdns.Server
	cur string
}

// Update (re)starts the responder for a, unless it is unchanged. An announcement without addresses stops it.
func (n *Announcer) Update(a Announcement) error {
	key := fmt.Sprint(a)
	n.mu.Lock()
	defer n.mu.Unlock()
	if key == n.cur && n.srv != nil {
		return nil
	}
	if n.srv != nil {
		_ = n.srv.Shutdown()
		n.srv = nil
	}
	n.cur = key
	if len(a.Addrs) == 0 || a.Port == 0 {
		return nil
	}
	ips := make([]net.IP, 0, len(a.Addrs))
	for _, ad := range a.Addrs {
		ips = append(ips, net.IP(ad.AsSlice()))
	}
	svc, err := mdns.NewMDNSService(InstanceName(a.Name), ServiceType, "local.", a.hostName(), a.Port, ips, a.TXT())
	if err != nil {
		return err
	}
	srv, err := mdns.NewServer(&mdns.Config{Zone: svc, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		return err
	}
	n.srv = srv
	return nil
}

// Close stops the responder.
func (n *Announcer) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.srv != nil {
		_ = n.srv.Shutdown()
		n.srv = nil
	}
	n.cur = ""
}
