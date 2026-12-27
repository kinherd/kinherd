// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"
	"time"
)

// Docker kills a container stop_grace_period after SIGTERM (10 s by default): the compose file must leave
// the bridge its drain plus the offline publish and disconnect (3 s), or running jobs get no answer.
func TestComposeStopGraceCoversDrain(t *testing.T) {
	b, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+stop_grace_period:\s*(\S+)\s*$`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no stop_grace_period: Docker's 10 s default is shorter than the %v drain", drainTimeout)
	}
	d, err := time.ParseDuration(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if d < drainTimeout+5*time.Second {
		t.Fatalf("stop_grace_period %v, want at least drain (%v) + 5 s", d, drainTimeout)
	}
}
