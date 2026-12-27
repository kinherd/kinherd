// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/protocol"
)

func TestSanitizeDirect(t *testing.T) {
	cert := strings.Repeat("ab", 32)
	d, err := sanitizeDirect(&protocol.Direct{Endpoints: []string{"https://192.168.100.2:9443/", "https://192.168.100.2:9443", "https://tv.local"},
		CertSha256: strings.ToUpper(cert[:4]) + ":" + cert[4:], Subnets: []string{"192.168.100.7/24", "fd00:1:2:3::/64"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.adv.Endpoints, ",") != "https://192.168.100.2:9443,https://tv.local" || d.adv.CertSha256 != cert ||
		strings.Join(d.adv.Subnets, ",") != "192.168.100.0/24,fd00:1:2:3::/64" || !d.hosts[0].IsValid() || d.hosts[1].IsValid() {
		t.Fatalf("normalised %+v %v", d.adv, d.hosts)
	}
	if d, err := sanitizeDirect(&protocol.Direct{}); d != nil || err != nil {
		t.Fatalf("empty must withdraw: %v %v", d, err)
	}
	for _, bad := range []protocol.Direct{
		{Endpoints: []string{"http://192.168.100.2"}, CertSha256: cert},
		{Endpoints: []string{"https://u:p@192.168.100.2"}, CertSha256: cert},
		{Endpoints: []string{"https://192.168.100.2/run"}, CertSha256: cert},
		{Endpoints: []string{"https://192.168.100.2?x=1"}, CertSha256: cert},
		{Endpoints: []string{"https://192.168.100.2"}, CertSha256: "abc"},
		{Endpoints: []string{"https://192.168.100.2"}, CertSha256: cert, Subnets: []string{"0.0.0.0/0"}},
		{Endpoints: []string{"https://192.168.100.2"}, CertSha256: cert, Subnets: []string{"10.0.0.0/8"}},
		{Endpoints: []string{"https://192.168.100.2"}, CertSha256: cert, Subnets: []string{"2001:db8::/32"}},
		{Endpoints: []string{"https://192.168.100.2"}, CertSha256: cert, Subnets: []string{"nope"}},
		{Endpoints: make([]string, MaxDirectEndpoints+1), CertSha256: cert},
	} {
		if _, err := sanitizeDirect(&bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
