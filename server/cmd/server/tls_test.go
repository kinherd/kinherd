// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
)

func TestLANSelfSigned(t *testing.T) {
	dir := t.TempDir()
	c, k, err := lanSelfSigned(dir, []string{"wss://192.168.20.20:8443/v1/nodes/connect", "wss://hub.lan/v1/nodes/connect"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	if len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "192.168.20.20" || len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "hub.lan" {
		t.Fatalf("SANs %v %v", leaf.IPAddresses, leaf.DNSNames)
	}
	sum, err := certSHA256(c)
	if err != nil || len(sum) != 64 {
		t.Fatalf("sum %q %v", sum, err)
	}
	// kept across restarts: the pin nodes learned stays valid
	c2, _, err := lanSelfSigned(dir, nil)
	if sum2, _ := certSHA256(c2); err != nil || sum2 != sum {
		t.Fatalf("regenerated: %q vs %q (%v)", sum2, sum, err)
	}
}
