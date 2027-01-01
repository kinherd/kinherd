// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"strings"
	"testing"
)

// The addresses of one IPv6 network (/64) share the limits of pairing, so they cannot use up the open device requests
// of the whole hub.
func TestPairingLimitsCountAnIPv6Network(t *testing.T) {
	e := newEnv(t, nil)
	post := func(path, body, ip string) int {
		return e.do("POST", path, "", []byte(body), "X-Forwarded-For", ip).status
	}
	host := func(i int) string { return fmt.Sprintf("2001:db8:0:1:%x::1", i) }
	const device, code, token = "/v1/nodes/pair/device", "/v1/nodes/pair", "/v1/nodes/pair/device/token"
	got := map[int]int{}
	for i := range 130 {
		got[post(device, `{"name":"tv"}`, host(i))]++
	}
	if got[200] != e.cfg.Pairing.AttemptsPer10Min || got[429] != 130-got[200] {
		t.Errorf("130 device requests from one /64: %v", got)
	}
	if st := post(code, `{"code":"AAAAAAAA"}`, host(200)); st != 429 {
		t.Errorf("a code from the same /64: %d", st)
	}
	for _, ip := range []string{"2001:db8:0:2::1", "203.0.113.7"} {
		if st := post(device, `{"name":"tv"}`, ip); st != 200 {
			t.Errorf("a device request from %s: %d", ip, st)
		}
		if st := post(code, `{"code":"AAAAAAAA"}`, ip); st != 403 {
			t.Errorf("a wrong code from %s: %d", ip, st)
		}
	}

	poll := `{"deviceCode":"` + strings.Repeat("0", 64) + `"}`
	for i := range 600 {
		if st := post(token, poll, host(i)); st != 403 {
			t.Fatalf("poll %d: %d", i, st)
		}
	}
	if st := post(token, poll, host(600)); st != 429 {
		t.Errorf("poll 601 of one /64: %d", st)
	}
	if st := post(token, poll, "2001:db8:0:2::1"); st != 403 {
		t.Errorf("a poll from another network: %d", st)
	}
}
