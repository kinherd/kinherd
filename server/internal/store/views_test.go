// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"math/rand/v2"
	"path"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// sharedWith is the plain question Shares.Model answers from one read: whether node key keyID may serve model for
// buyer: some group shares it with the model, buyer is an active member of that group, and the node's owner and the
// buyer are both active accounts.
func sharedWith(s *Store, buyer, keyID int64, model string) (bool, error) {
	rows, err := s.db.Query(`SELECT gs.models FROM group_shares gs
		JOIN groups_ g ON g.id=gs.group_id
		JOIN group_members m ON m.group_id=gs.group_id AND m.owner_id=? AND m.status='active'
		JOIN keys k ON k.id=gs.key_id AND k.owner_id=g.owner_id AND k.revoked_at IS NULL AND k.enabled=1
		JOIN users ou ON ou.owner_id=g.owner_id AND ou.status='active'
		JOIN users bu ON bu.owner_id=m.owner_id AND bu.status='active'
		WHERE gs.key_id=?`, buyer, keyID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var models string
		if err := rows.Scan(&models); err != nil {
			return false, err
		}
		for _, m := range strings.Split(models, ",") {
			if m == "*" || m == model {
				return true, nil
			}
			if ok, _ := path.Match(m, model); ok {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// SharesFor and MayEarn answer for many devices at once what sharedWith, SharesDeviceWith and CanEarn answer for one:
// random groups, accounts, freezes and earnings. 40 rounds are 46,080 questions; 8 keep the race tests short.
func TestViewsAnswerAsTheSingleQueries(t *testing.T) {
	s := open(t)
	s.db.SetMaxOpenConns(1) // the pragma below holds for one connection
	ex := func(q string, a ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, a...); err != nil {
			t.Fatal(q, err)
		}
	}
	ex(`PRAGMA foreign_keys=0`)
	r := rand.New(rand.NewPCG(3, 4))
	pick := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	const accounts = 8 // owners 2 to 9, each with the node keys 10*owner and 10*owner+1
	account := func() int { return 2 + r.IntN(accounts) }
	for o := 2; o < 2+accounts; o++ {
		ex(`INSERT INTO owners(id,name,created_at) VALUES(?,?,1)`, o, fmt.Sprint("o", o))
	}
	now, said, questions := time.Now(), map[string]int{}, 0
	same := func(kind, what string, one, many bool) {
		t.Helper()
		if one != many {
			t.Fatalf("%s %s: alone %v, together %v", kind, what, one, many)
		}
		said[fmt.Sprint(kind, " ", one)]++
	}
	for round := range 8 {
		for _, table := range []string{"group_shares", "group_members", "groups_", "users", "keys", "credit_freezes", "credit_earn_daily"} {
			ex(`DELETE FROM ` + table)
		}
		for o := 2; o < 2+accounts; o++ {
			if r.IntN(8) > 0 {
				ex(`INSERT INTO users(owner_id,handle,webauthn_id,status,created_at) VALUES(?,?,?,?,1)`, o, fmt.Sprint("u", o), []byte(fmt.Sprint("w", o)), pick("active", "active", "active", "disabled"))
			}
			for key := o * 10; key < o*10+2; key++ {
				var revoked any
				if r.IntN(8) == 0 {
					revoked = 5
				}
				ex(`INSERT INTO keys(id,name,kind,prefix,hash,scopes,created_at,owner_id,enabled,revoked_at) VALUES(?,?,'node','p',?,'["*"]',1,?,?,?)`,
					key, fmt.Sprint("k", key), fmt.Sprint("h", key), o, min(r.IntN(8), 1), revoked)
			}
		}
		for g := 1; g <= 6; g++ {
			owner := account()
			ex(`INSERT INTO groups_(id,owner_id,name,created_at) VALUES(?,?,?,1)`, g, owner, fmt.Sprint("g", g))
			for range 4 {
				ex(`INSERT OR IGNORE INTO group_members(group_id,owner_id,status,invited_at) VALUES(?,?,?,1)`, g, account(), pick("active", "active", "invited"))
			}
			for _, sharer := range []int{owner, owner, owner, account()} { // the last may be another account's key
				ex(`INSERT OR IGNORE INTO group_shares(group_id,key_id,models) VALUES(?,?,?)`, g, sharer*10+r.IntN(2), pick("*", "llm", "clip-*,x", "a,llm", ""))
			}
		}
		for i := range 4 {
			var lifted any
			if r.IntN(3) == 0 {
				lifted = 9
			}
			ex(`INSERT INTO credit_freezes(ref,owner_id,node_key,reason,actor,created_at,lifted_at) VALUES(?,?,?,'r','a',1,?)`,
				fmt.Sprint(pick("canary:", "op:"), round, i), account(), []int{0, account()*10 + r.IntN(2)}[r.IntN(2)], lifted)
		}
		for range 20 {
			ex(`INSERT OR IGNORE INTO credit_earn_daily(day,seller,buyer,earned,requests) VALUES(?,?,?,?,1)`, Day(now.AddDate(0, 0, -r.IntN(2))), account(), account(), r.IntN(100))
		}
		var at []SellerNode
		var amounts []credits.Micro // not the same for two nodes of one seller
		for o := int64(2); o < 2+accounts; o++ {
			at = append(at, SellerNode{o, o * 10}, SellerNode{o, o*10 + 1})
			amounts = append(amounts, credits.Micro(r.IntN(30)), credits.Micro(10+r.IntN(60)))
		}
		for buyer := int64(2); buyer < 2+accounts; buyer++ {
			shares, err := s.SharesFor(buyer)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range at {
				one, err := s.SharesDeviceWith(buyer, n.NodeKey)
				if err != nil {
					t.Fatal(err)
				}
				same("device", fmt.Sprintf("%d of %d for %d", n.NodeKey, n.Seller, buyer), one, shares.Device(n.NodeKey))
				for _, model := range []string{"llm", "clip-b", "x", "a", "zz", ""} {
					one, err := sharedWith(s, buyer, n.NodeKey, model)
					if err != nil {
						t.Fatal(err)
					}
					same("share", fmt.Sprintf("%d of %d for %d, model %q", n.NodeKey, n.Seller, buyer, model), one, shares.Model(n.NodeKey, model))
					questions++
				}
			}
			for _, pol := range []credits.EarnPolicy{{}, {MaxPerDay: 150, PairShare: 25}, {MaxPerDay: 60, PairShare: 100}} {
				may, err := s.MayEarn(buyer, at, amounts, pol, now)
				if err != nil {
					t.Fatal(err)
				}
				for i, n := range at {
					one, _, err := s.CanEarn(n.Seller, buyer, n.NodeKey, amounts[i], pol, now)
					if err != nil {
						t.Fatal(err)
					}
					same("earn", fmt.Sprintf("%s: %d of %d from %d, %+v", amounts[i], n.NodeKey, n.Seller, buyer, pol), one, may[i])
					questions++
				}
			}
		}
	}
	t.Log(questions, said)
	for _, k := range []string{"device true", "device false", "share true", "share false", "earn true", "earn false"} {
		if said[k] < 20 {
			t.Errorf("only %d answers %q: the data does not test it", said[k], k)
		}
	}
}

// MayEarn looks up the sellers it is asked about, not every row of the day or every freeze of the hub.
func TestMayEarnReadsTheSellersOnly(t *testing.T) {
	s := open(t)
	if p := plan(t, s, sellersEarned); !strings.Contains(p, "SEARCH credit_earn_daily") || !strings.Contains(p, "day=? AND seller=?") {
		t.Errorf("earnings:\n%s", p)
	}
	if p := plan(t, s, sellersFrozen); !strings.Contains(p, "credit_freezes_owner (owner_id=?)") {
		t.Errorf("freezes:\n%s", p)
	}
}

// The ledger checks read beside a writer: they neither wait for the write lock nor take it.
func TestLedgerChecksDoNotWaitForWriters(t *testing.T) {
	s := open(t)
	defer lockWrites(t, s)()
	for name, check := range map[string]func() error{"LedgerCheck": s.LedgerCheck, "CreditCheck": s.CreditCheck} {
		t0 := time.Now()
		if err := check(); err != nil || time.Since(t0) > 2*time.Second { // a writer waits 5 s, then fails
			t.Errorf("%s: %v after %v", name, err, time.Since(t0))
		}
	}
}
