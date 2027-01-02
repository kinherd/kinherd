// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// chatPackage is the installed chat package that the running model m comes from, nil when it is one of config.json.
func chatPackage(p config.Paths, keys []trust.Key, m llm.Status) *pkg.Package {
	ring, err := trust.NewKeyring(keys)
	if err != nil {
		return nil
	}
	q, err := pkg.Load(filepath.Join(p.Models(), m.ID), ring, false)
	if err != nil || q.Manifest.Task != pkg.TaskChat {
		return nil
	}
	if m.State == llm.StateLoaded && (m.Pins == nil || !slices.Contains(m.Pins.Model, q.Manifest.SHA256)) { // put there after the node started
		return nil
	}
	return q
}

// printPackage says what the package of chat model m is and whether others may use it.
func printPackage(w io.Writer, q *pkg.Package, keys []trust.Key, m llm.Status, st node.Status) {
	signer := "not signed"
	if q.SignedBy != "" {
		signer = "signed by publisher key " + q.SignedBy
		if i := slices.IndexFunc(keys, func(k trust.Key) bool { return k.KeyID == q.SignedBy && k.Name != "" }); i >= 0 {
			signer += " (" + keys[i].Name + ")"
		}
	}
	fmt.Fprintf(w, "    package: %s v%s, %s\n", q.Manifest.ID, q.Manifest.Version, signer)
	if why := notForOthers(q, m, st); why != "" {
		fmt.Fprintf(w, "    others may use it: no, %s\n", why)
	} else {
		fmt.Fprintln(w, "    others may use it: yes")
	}
}

// notForOthers is why the node refuses other owners' requests to the chat model m of package q now, "" when it takes them:
// the model's own verdict (llm.Status.OwnerOnly), the revocation list's and the policy's. A pause comes before a verdict
// that only waits for llama-server to start or for the check of its sandbox.
func notForOthers(q *pkg.Package, m llm.Status, st node.Status) string {
	sb := m.Sandbox
	lasting := q.SignedBy == "" || sb != nil && (sb.Checked || sb.Kind == llm.KindNone)
	switch r := st.Revocations; {
	case m.Error != "":
		return m.Error
	case m.OwnerOnly != "" && (lasting || st.Policy.Serving):
		return m.OwnerOnly
	case r != nil && r.OtherOwners == "refused":
		return r.Reason
	case !st.Policy.Serving:
		return "the node is paused: " + st.Policy.Reason
	case m.State != llm.StateLoaded:
		return "it is not loaded yet"
	}
	return ""
}
