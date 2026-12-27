// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"testing"

	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/jobkey"
)

// The update trial starts right after Serve returns and opens the same sealing keys: Serve must release them.
func TestServeReleasesSealingKeys(t *testing.T) {
	t.Setenv("AIGW_SEALING", "")
	t.Setenv("AIGW_MDNS", "off")
	n := testNode(t)
	n.Creds.WSURL = "ws://127.0.0.1:1/v1/nodes/connect"
	n.Creds.Pin.Link = hub.Origin(n.Creds.WSURL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := n.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if n.link.JobKeys == nil {
		t.Fatal("Serve opened no sealing keys")
	}
	keys, err := jobkey.Open(n.Paths.Config)
	if err != nil {
		t.Fatalf("sealing keys still held after Serve returned: %v", err)
	}
	keys.Close()
}
