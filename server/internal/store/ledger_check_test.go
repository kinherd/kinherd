// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// move is the SQL of a balanced ledger transaction that takes amount from an account back to the issuance account.
func move(kind string, owner int64, amount credits.Micro) string {
	from := fmt.Sprintf(`(SELECT id FROM ledger_accounts WHERE kind='%s' AND owner_id=%d)`, kind, owner)
	return fmt.Sprintf(`INSERT INTO ledger_tx(id,kind,ref,created_at) VALUES(1000,'adjust','damage',0);
		INSERT INTO ledger_entries(tx_id,account_id,amount,created_at) VALUES(1000,%[1]s,-%[2]d,0),(1000,1,%[2]d,0);
		UPDATE ledger_accounts SET balance=balance-%[2]d WHERE id=%[1]s;
		UPDATE ledger_accounts SET balance=balance+%[2]d WHERE id=1`, from, int64(amount))
}

// Every kind of damage to the ledger is reported: LedgerCheck sees what breaks the double-entry tables, CreditCheck
// also what breaks the entries and pending lots beside them.
func TestLedgerChecksFindDamage(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		ledger    bool // LedgerCheck alone must notice
	}{
		{"wallet balance", `UPDATE ledger_accounts SET balance=balance+1 WHERE kind='wallet' AND owner_id=2`, true},
		{"wallet and issuance moved", `UPDATE ledger_accounts SET balance=balance+CASE kind WHEN 'issuance' THEN -5 ELSE 5 END
			WHERE kind='issuance' OR (kind='wallet' AND owner_id=2)`, true},
		{"unbalanced transaction", `UPDATE ledger_entries SET amount=amount+1 WHERE id=(SELECT MIN(id) FROM ledger_entries)`, true},
		{"two transactions off, every sum right", `WITH e AS (SELECT MIN(id) lo, MAX(id) hi FROM ledger_entries
			WHERE account_id=(SELECT id FROM ledger_accounts WHERE kind='wallet' AND owner_id=2))
			UPDATE ledger_entries SET amount=amount+CASE id WHEN (SELECT lo FROM e) THEN 1 ELSE -1 END WHERE id IN (SELECT lo FROM e UNION SELECT hi FROM e)`, true},
		{"ledger entry removed", `DELETE FROM ledger_entries WHERE id=(SELECT MAX(id) FROM ledger_entries)`, true},
		{"negative wallet", `PRAGMA ignore_check_constraints=ON;` + move("wallet", 2, 1000*c1), true},
		{"open hold amount", `UPDATE holds SET amount=amount+1 WHERE state='held'`, true},
		{"credit entry amount", `UPDATE credit_entries SET amount=amount+1 WHERE id=(SELECT MIN(id) FROM credit_entries WHERE owner_id<>0)`, false},
		{"credit entry removed", `DELETE FROM credit_entries WHERE id=(SELECT MIN(id) FROM credit_entries WHERE owner_id<>0)`, false},
		{"platform entry amount", `UPDATE credit_entries SET amount=amount+1 WHERE owner_id=0`, false},
		{"lot amount", `UPDATE credit_pending SET amount=amount+1`, false},
		{"lot state", `UPDATE credit_pending SET state='available'`, false},
		{"pending account", move("pending", 3, 1), false},
		{"lot of another owner's entry", `UPDATE credit_pending SET entry_id=(SELECT id FROM credit_entries WHERE kind='spend')`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := open(t)
			s.DB().SetMaxOpenConns(1) // the pragma below holds for one connection
			f := &creditFix{t: t, s: s, now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
			f.buyer, f.seller = f.owner("buyer"), f.owner("seller") // owners 2 and 3
			f.node = f.nodeKey("tv", f.seller)
			f.grant(f.buyer, 100*c1)
			f.reserve("r:1:a", 4*c1)
			if _, err := s.SettleHold("r:1:a", f.settlement(4*c1), credits.EarnPolicy{Pending: time.Hour}, f.now); err != nil {
				t.Fatal(err)
			}
			f.reserve("r:2:a", c1)
			f.check()
			if _, err := s.DB().Exec(`PRAGMA foreign_keys=OFF`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB().Exec(c.sql); err != nil {
				t.Fatal(err)
			}
			if err := s.CreditCheck(); err == nil {
				t.Error("CreditCheck did not notice")
			} else {
				t.Log(err)
			}
			if err := s.LedgerCheck(); (err != nil) != c.ledger {
				t.Errorf("LedgerCheck: %v", err)
			}
		})
	}
}

// A reversal whose settlement lost its spend entry, or whose spend is below the earn, is refused and moves nothing.
func TestReverseEarnRefusesDamagedSettlement(t *testing.T) {
	for name, q := range map[string]string{
		"no spend entry":       `DELETE FROM credit_entries WHERE kind='spend'`,
		"spend below the earn": `UPDATE credit_entries SET amount=-1 WHERE kind='spend'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := &creditFix{t: t, s: open(t), now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
			f.buyer, f.seller = f.owner("buyer"), f.owner("seller")
			f.node = f.nodeKey("tv", f.seller)
			f.grant(f.buyer, 10*c1)
			f.reserve("r:1:a", 4*c1)
			res, err := f.s.SettleHold("r:1:a", f.settlement(4*c1), credits.EarnPolicy{Pending: time.Hour}, f.now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB().Exec(q); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.s.ReverseEarn(CreditReversal{Entry: res.Entries[1].ID, Ref: "r", Reason: "x", Actor: "y"}, f.now); err == nil {
				t.Fatal("reversed")
			}
			if b, _ := f.s.Balance(f.buyer); b != 6*c1 {
				t.Fatalf("buyer %s", b)
			}
		})
	}
}

// Requests that reserve and settle while the checks read are no damage.
func TestLedgerChecksUnderLoad(t *testing.T) {
	s := open(t)
	f := &creditFix{t: t, s: s, now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
	f.buyer, f.seller = f.owner("buyer"), f.owner("seller")
	f.node = f.nodeKey("tv", f.seller)
	f.grant(f.buyer, 100000*c1)
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			ref := fmt.Sprintf("r:%d:a", i)
			_, err := s.Reserve(f.req(ref, c1))
			if err == nil {
				_, err = s.SettleHold(ref, f.settlement(c1), credits.EarnPolicy{Pending: time.Hour}, f.now)
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	alarms := 0
	for range 150 {
		if s.LedgerCheck() != nil {
			alarms++
		}
		if s.CreditCheck() != nil {
			alarms++
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if alarms > 0 {
		t.Errorf("%d of 300 checks saw damage that is not there", alarms)
	}
}

// The checks only read: they answer while another transaction holds the write lock, so they never hold up a reservation.
func TestLedgerChecksTakeNoWriteLock(t *testing.T) {
	t.Parallel()
	s := open(t)
	defer lockWrites(t, s)()
	if err := s.LedgerCheck(); err != nil {
		t.Errorf("LedgerCheck: %v", err)
	}
	if err := s.CreditCheck(); err != nil {
		t.Errorf("CreditCheck: %v", err)
	}
}
