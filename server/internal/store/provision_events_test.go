// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// rawOptinStatus is the stored status (not the read-time view).
func rawOptinStatus(t *testing.T, s *Store, id, key int64) string {
	t.Helper()
	var st string
	if err := s.db.QueryRow(`SELECT status FROM provision_optins WHERE request_id=? AND node_key_id=?`, id, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// withdrawnEvents counts owner's provision-withdrawn account events (actor system) with reason, and owner's
// provision.withdrawn outbox events with reason.
func withdrawnEvents(t *testing.T, s *Store, owner int64, reason string) (account, outbox int) {
	t.Helper()
	evs, _ := s.AccountEvents(owner, 500)
	for _, e := range evs {
		if e.Event == "provision-withdrawn" && strings.HasSuffix(e.Detail, " "+reason) && e.Actor == "system" {
			account++
		}
	}
	out, _ := s.EventsAfter(0, 1000, owner)
	for _, e := range out {
		if e.Type == EventProvisionWithdrawn && strings.Contains(string(e.Body), `"reason":"`+reason+`"`) {
			outbox++
		}
	}
	return account, outbox
}

func TestProvisionAutomaticWithdrawalsTellTheOwner(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.owner.Owner, p.ID, f.ownerNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	// removal by the group's owner: one transaction, and the member is told
	if err := s.RemoveFromGroup(f.owner.Owner, f.group, f.member.Owner); err != nil {
		t.Fatal(err)
	}
	if st := rawOptinStatus(t, s, p.ID, f.memberNode); st != OptinWithdrawn {
		t.Fatalf("after removal: %s", st)
	}
	if a, o := withdrawnEvents(t, s, f.member.Owner, ReasonLeftGroup); a != 1 || o != 1 {
		t.Fatalf("left-group events: account %d outbox %d", a, o)
	}
	// closing tells the remaining device's owner, and an already withdrawn one is not told again
	if _, err := s.CloseProvisionRequest(f.owner.Owner, p.ID, f.now); err != nil {
		t.Fatal(err)
	}
	if a, o := withdrawnEvents(t, s, f.owner.Owner, ReasonClosed); a != 1 || o != 1 {
		t.Fatalf("closed events: account %d outbox %d", a, o)
	}
	if a, _ := withdrawnEvents(t, s, f.member.Owner, ReasonClosed); a != 0 {
		t.Fatal("an already withdrawn opt-in was told again")
	}
	if got, _ := s.ProvisionRequestFor(f.owner.Owner, p.ID, f.now); got.ClosedReason != ReasonClosed {
		t.Fatalf("closedReason %q", got.ClosedReason)
	}
	// expiry
	n := f.req("r2")
	n.ValidUntil = f.now.Add(time.Hour)
	p2, err := s.CreateProvisionRequest(n, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.owner.Owner, p2.ID, f.ownerNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExpireProvisionRequests(f.now.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if a, o := withdrawnEvents(t, s, f.owner.Owner, ReasonExpired); a != 1 || o != 1 {
		t.Fatalf("expired events: account %d outbox %d", a, o)
	}
	// revoked
	p3, err := s.CreateProvisionRequest(f.req("r3"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.owner.Owner, p3.ID, f.ownerNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	c, err := s.CloseRevokedProvision(p3.ID, f.now)
	if err != nil || c.Status != ProvisionClosed || c.ClosedReason != ReasonRevoked {
		t.Fatalf("revoked close: %+v %v", c, err)
	}
	if a, o := withdrawnEvents(t, s, f.owner.Owner, ReasonRevoked); a != 1 || o != 1 {
		t.Fatalf("revoked events: account %d outbox %d", a, o)
	}
	if _, err := s.CloseRevokedProvision(p3.ID, f.now); !errors.Is(err, ErrProvisionNotOpen) {
		t.Fatalf("closed twice: %v", err)
	}
}

func TestProvisionLeavingTellsTheMember(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := s.AnswerGroupInvite(f.member.Owner, f.group, false); err != nil {
		t.Fatal(err)
	}
	if err := s.AnswerGroupInvite(f.member.Owner, f.group, false); !errors.Is(err, ErrNoGroup) {
		t.Fatalf("leaving twice: %v", err)
	}
	if st := rawOptinStatus(t, s, p.ID, f.memberNode); st != OptinWithdrawn {
		t.Fatalf("after leaving: %s", st)
	}
	if a, o := withdrawnEvents(t, s, f.member.Owner, ReasonLeftGroup); a != 1 || o != 1 {
		t.Fatalf("left-group events: account %d outbox %d", a, o)
	}
}

func TestProvisionRemovedDeviceIsWithdrawnInTheDatabase(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeOwnerKey(f.member.Owner, f.memberNode); err != nil {
		t.Fatal(err)
	}
	if st := rawOptinStatus(t, s, p.ID, f.memberNode); st != OptinWithdrawn {
		t.Fatalf("revoked key's opt-in stored as %s", st)
	}
	if a, o := withdrawnEvents(t, s, f.member.Owner, ReasonDeviceRemoved); a != 1 || o != 1 {
		t.Fatalf("device-removed events: account %d outbox %d", a, o)
	}
	// a device whose approval is rejected (opted in while it had no approval row)
	if _, err := s.OptIn(f.owner.Owner, p.ID, f.ownerNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO node_approvals(key_id,node_name,status,source,created_at) VALUES(?,?,'pending','pair',?)`,
		f.ownerNode, "powner.mac", f.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.DecideApproval(f.ownerNode, false); err != nil {
		t.Fatal(err)
	}
	if st := rawOptinStatus(t, s, p.ID, f.ownerNode); st != OptinWithdrawn {
		t.Fatalf("rejected key's opt-in stored as %s", st)
	}
	if a, _ := withdrawnEvents(t, s, f.owner.Owner, ReasonDeviceRemoved); a != 1 {
		t.Fatalf("rejected device events: %d", a)
	}
}
