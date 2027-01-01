// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"reflect"
	"testing"

	"kinherd.dev/hub/server/internal/protocol"
)

// ownerT records what the run would tell its node about the job's owner.
type ownerT struct{ other bool }

func (o *ownerT) run(ctx context.Context, _, _ string, _ []byte) (Answer, error) {
	o.other = runOtherOwner(ctx)
	return Answer{Status: 200, Body: []byte(`{}`)}, nil
}
func (o *ownerT) close(int, string) {}

// A run that does not say whose job it is counts as another owner's, so a node with a stale revocation list refuses it.
func TestOtherOwnerIsTheDefault(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	x := &ownerT{}
	_, _, _ = m.attach(&Node{Name: "a", KeyID: 7, Source: SourceWebSocket, t: x}, []protocol.Model{{ID: "m"}})
	own := func(keyID int64) bool { return keyID != 7 }
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"not said", context.Background(), true},
		{"own", WithOtherOwner(context.Background(), own), false},
		{"other", WithOtherOwner(context.Background(), func(int64) bool { return true }), true},
	} {
		if _, err := m.Run(tc.ctx, "m", "x", nil); err != nil || x.other != tc.want {
			t.Errorf("%s: otherOwner %v (%v), want %v", tc.name, x.other, err, tc.want)
		}
	}
	if !runOtherOwner(context.Background()) {
		t.Error("a transport called without the answer must say other owner")
	}
}

// The selector of a run sees the same candidates as Candidates lists.
func TestSelectorSeesFullCandidates(t *testing.T) {
	m := NewManager(Config{HubName: "hub"})
	n := &Node{Name: "a", KeyID: 7, Source: SourceWebSocket, t: &ownerT{}, LANLink: true, protect: &protocol.Protections{Serving: true},
		features: []string{protocol.FeatureSealAlias, protocol.FeaturePerBuyerKeys, protocol.FeatureRevocations}}
	_, _, _ = m.attach(n, []protocol.Model{{ID: "m", State: "loaded"}})
	want := m.Candidates("m")
	var got []Candidate
	_, err := m.RunSelect(context.Background(), "m", "x", nil, func(cs []Candidate) []string { got = cs; return []string{"a"} })
	if err != nil || !reflect.DeepEqual(got, want) || !got[0].SealAlias || !got[0].PerBuyer {
		t.Errorf("%v: selector saw %+v, want %+v", err, got, want)
	}
}
