// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
)

// letGoTime is how long a running node may keep the old key for its running jobs; unpairTime bounds each request.
// Tests shorten them.
var letGoTime, unpairTime = 30 * time.Second, 10 * time.Second

// untilStopped is a context that ends at Ctrl-C, SIGTERM or when the terminal closes (not under nohup).
func untilStopped() (context.Context, context.CancelFunc) {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signal.NotifyContext(context.Background(), signals...)
}

// removeOldKey has the hub remove the key of old, a pairing this machine does not use any more, and returns what to
// tell the person. It never fails: the pairing on this machine has changed already, whatever the hub says. The end of ctx
// ends only the wait for a running node: the key is gone from this machine, so no later command could ask.
func removeOldKey(ctx context.Context, p config.Paths, old *config.Credentials) string {
	waitLetGo(ctx, p)
	ctx = context.WithoutCancel(ctx)
	left := fmt.Sprintf("If that node is still listed on %s (the dashboard's Nodes page, or Devices in your account), remove it there yourself.", old.Hub)
	gone, err := unpair(ctx, old)
	switch {
	case err != nil:
		return fmt.Sprintf("The hub did not confirm that it removed the old key of node %q: %v.\n%s", old.NodeName, err, left)
	case gone:
		return fmt.Sprintf("The hub does not accept the old key of node %q any more: it was removed, or its account is switched off.\n%s", old.NodeName, left)
	}
	return fmt.Sprintf("The hub removed the old key of node %q.", old.NodeName)
}

// waitLetGo waits until a running node has noticed the change, finished its jobs and ended or started again: the hub
// closes the connection of a key it removes. A node of another version may not notice, so nothing waits for it.
func waitLetGo(ctx context.Context, p config.Paths) {
	first, ok := runningNode(p)
	if !ok || first.Version != Version {
		return
	}
	for end := time.Now().Add(letGoTime); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(200 * time.Millisecond) {
		if st, ok := runningNode(p); !ok || !st.StartedAt.Equal(first.StartedAt) {
			return
		}
	}
}

// unpair asks the hub to remove c's own key (docs/PAIRING.md, "Unpairing"), at the addresses the node link uses. gone:
// the hub does not accept the key any more.
func unpair(ctx context.Context, c *config.Credentials) (gone bool, err error) {
	if err := c.Pin.CheckLink(c.WSURL, c.Pin.CertSHA256); err != nil {
		return false, err
	}
	for _, e := range append([]hub.Endpoint{{URL: c.WSURL, CertSHA256: c.Pin.CertSHA256}}, hub.CleanLAN(c.LAN)...) {
		status, e2 := postUnpair(ctx, e, c.Token)
		switch {
		case status == http.StatusOK:
			return false, nil
		case status == http.StatusUnauthorized:
			return true, nil
		case e2 == nil:
			e2 = fmt.Errorf("it answered %d %s", status, http.StatusText(status))
		}
		if err == nil { // the one of the hub's own address
			err = e2
		}
	}
	return false, err
}

func postUnpair(ctx context.Context, e hub.Endpoint, token string) (status int, err error) {
	u, err := url.Parse(e.URL) // ws(s)://…/v1/nodes/connect
	if err != nil {
		return 0, err
	}
	u = u.JoinPath("../unpair")
	u.Scheme = "http" + strings.TrimPrefix(u.Scheme, "ws")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	c := hub.HTTPClient(e.CertSHA256, unpairTime)
	defer c.CloseIdleConnections()
	res, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	return res.StatusCode, nil
}
