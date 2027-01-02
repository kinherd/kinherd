// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// The credits ledger's methods (docs/CREDITS.md). Every method runs in one ledgerTx: the double-entry movement
// (ledger_tx, ledger_entries), the append-only credit_entries that describe it and the credits.* events are
// written together or not at all. Amounts are micro-credits; times unix ms.

// Input and state errors of the credits ledger.
var (
	// ErrCreditInput wraps a refused argument (a missing ref, reason or actor, an amount out of range).
	ErrCreditInput = errors.New("credits: invalid input")
	// ErrRefConflict is a ref that was already used by another kind of write (an adjustment and a reversal).
	ErrRefConflict  = errors.New("credits: ref already used by another write")
	errCreditHold   = errors.New("hold: a credit hold settles through SettleHold or ReleaseHold")
	errNoCreditHold = errors.New("hold: not a credit hold")
	// ErrEarnCap refuses a credit hold whose earn would take the seller over its daily or per-pair cap, counting
	// the seller's credit holds still running.
	ErrEarnCap = errors.New("credits: the device's owner has reached today's earn cap")
	// ErrEarnFrozen refuses a credit hold for a seller (or node) whose earnings are frozen.
	ErrEarnFrozen = errors.New("credits: the device's earnings are frozen")
)

func inputErr(msg string) error { return fmt.Errorf("%w: %s", ErrCreditInput, msg) }

func checkText(name, v string, max int) error {
	if v == "" || len(v) > max || strings.TrimSpace(v) != v {
		return inputErr(fmt.Sprintf("%s: 1..%d characters", name, max))
	}
	return nil
}

func checkAmount(a credits.Micro, signed bool) error {
	if a == 0 || a > credits.Max || a < -credits.Max || (!signed && a < 0) {
		if signed {
			return inputErr("credits: not 0, at most one billion either way")
		}
		return inputErr("credits: more than 0, at most one billion")
	}
	return nil
}

// --- entries ---

func insertEntry(tx *sql.Tx, e *CreditEntry, txID int64) error {
	res, err := tx.Exec(`INSERT INTO credit_entries(ref,kind,owner_id,amount,counterparty,model,size_class,node_key,hold_id,price_version,tx_id,
		tag,memo,reason,actor,reverses,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.Ref, e.Kind, e.Owner, int64(e.Amount), e.Counterparty, e.Model, string(e.SizeClass), e.NodeKey, e.HoldID, e.PriceVersion, txID,
		e.Tag, e.Memo, e.Reason, e.Actor, e.Reverses, e.CreatedAt.UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrDuplicate
		}
		return err
	}
	e.ID, _ = res.LastInsertId()
	e.CreatedAt = time.UnixMilli(e.CreatedAt.UnixMilli()).UTC()
	return nil
}

// legacyEntries describes a capture of the listing-priced market (Capture, CaptureUse, CaptureLateUse): spend on
// the buyer, earn on the seller (straight to the wallet), fee on the platform; nothing when nothing was charged.
// It writes no event: only credit holds do.
func legacyEntries(tx *sql.Tx, base string, h Hold, seller int64, amount, fee credits.Micro, txID, now int64) error {
	if amount <= 0 {
		return nil
	}
	at := time.UnixMilli(now).UTC()
	es := []CreditEntry{{Ref: base + ":spend", Kind: credits.KindSpend, Owner: h.Buyer, Amount: -amount, Counterparty: seller}}
	if amount-fee > 0 {
		es = append(es, CreditEntry{Ref: base + ":earn", Kind: credits.KindEarn, Owner: seller, Amount: amount - fee, Counterparty: h.Buyer})
	}
	if fee > 0 {
		es = append(es, CreditEntry{Ref: base + ":fee", Kind: credits.KindFee, Owner: credits.PlatformOwner, Amount: fee})
	}
	for i := range es {
		es[i].Model, es[i].HoldID, es[i].CreatedAt = h.Model, h.ID, at
		if err := insertEntry(tx, &es[i], txID); err != nil {
			return err
		}
	}
	return nil
}

const entrySelect = `SELECT e.id,e.ref,e.kind,e.owner_id,e.amount,e.counterparty,e.model,e.size_class,e.node_key,COALESCE(k.name,''),e.hold_id,
	e.price_version,e.tag,e.memo,e.reason,e.actor,e.reverses,e.created_at,p.state,p.release_at,p.done_at
	FROM credit_entries e LEFT JOIN keys k ON e.node_key<>0 AND k.id=e.node_key LEFT JOIN credit_pending p ON p.entry_id=e.id`

func scanEntry(row interface{ Scan(...any) error }) (CreditEntry, error) {
	var e CreditEntry
	var amount, created int64
	var size string
	var state sql.NullString
	var release, done sql.NullInt64
	if err := row.Scan(&e.ID, &e.Ref, &e.Kind, &e.Owner, &amount, &e.Counterparty, &e.Model, &size, &e.NodeKey, &e.Node, &e.HoldID,
		&e.PriceVersion, &e.Tag, &e.Memo, &e.Reason, &e.Actor, &e.Reverses, &created, &state, &release, &done); err != nil {
		return e, err
	}
	e.Amount, e.SizeClass, e.CreatedAt = credits.Micro(amount), credits.SizeClass(size), time.UnixMilli(created).UTC()
	if e.Kind == credits.KindEarn {
		switch {
		case !state.Valid: // earned straight into the wallet
			e.LotState, e.AvailableAt = credits.LotAvailable, &e.CreatedAt
		case state.String == credits.LotAvailable && done.Valid:
			t := time.UnixMilli(done.Int64).UTC()
			e.LotState, e.AvailableAt = state.String, &t
		case state.String == credits.LotPending || state.String == credits.LotFrozen:
			t := time.UnixMilli(release.Int64).UTC()
			e.LotState, e.AvailableAt = state.String, &t
		default:
			e.LotState = state.String
		}
	} else {
		e.Node = ""
	}
	return e, nil
}

func entriesQuery(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]CreditEntry, error) {
	rows, err := q.Query(entrySelect+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CreditEntry{}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func entryJSON(e CreditEntry, pending bool) credits.EntryJSON {
	return credits.EntryJSON{ID: e.ID, Kind: e.Kind, Owner: e.Owner, Amount: e.Amount, Pending: pending}
}

func addCreditEvent(tx *sql.Tx, typ, part string, owner int64, now time.Time, data any) (string, error) {
	id := DerivedEventID(typ, part)
	if _, err := addEventTx(tx, id, typ, owner, now, data); err != nil {
		return "", fmt.Errorf("event %s: %w", typ, err)
	}
	return id, nil
}

// --- holds ---

func holdTx(tx *sql.Tx, ref string) (Hold, error) {
	return scanHold(tx.QueryRow(`SELECT `+holdCols+` FROM holds WHERE ref=?`, ref))
}

// releaseTx gives what a held hold still reserves back to the buyer and closes it; a credit hold records
// credits.released with reason.
func releaseTx(tx *sql.Tx, h Hold, reason string, now time.Time) (string, error) {
	ms := now.UnixMilli()
	hacc, err := accountID(tx, "holds", 0)
	if err != nil {
		return "", err
	}
	buyer, err := accountID(tx, "wallet", h.Buyer)
	if err != nil {
		return "", err
	}
	memo := h.Model
	if reason != "" {
		memo = reason
	}
	if err := post(tx, "refund", "refund:"+h.Ref, h.ID, memo, ms, []leg{{hacc, -int64(h.Remaining())}, {buyer, int64(h.Remaining())}}); err != nil {
		return "", err
	}
	state := HoldRefunded
	if h.Captured > 0 {
		state = HoldCaptured
	}
	if _, err := tx.Exec(`UPDATE holds SET state=?, settled_at=? WHERE id=? AND state='held'`, state, ms, h.ID); err != nil {
		return "", err
	}
	if h.SizeClass == "" {
		return "", nil
	}
	return addCreditEvent(tx, credits.EventReleased, h.Ref, h.Buyer, now, credits.ReleasedData{Hold: h.Ref, HoldID: h.ID, Model: h.Model,
		SizeClass: h.SizeClass, Amount: h.Remaining(), Buyer: h.Buyer, Reason: reason, ReleasedAt: now.UTC()})
}

// ReleaseHold gives a hold back to the buyer in full; a credit hold records credits.released. ErrNotHeld when it
// was settled or released already (nothing changes).
func (s *Store) ReleaseHold(ref, reason string, now time.Time) (Hold, error) {
	if reason == "" {
		reason = credits.ReleaseNotServed
	}
	err := s.ledgerTx(func(tx *sql.Tx) error {
		h, err := holdTx(tx, ref)
		if err != nil {
			return err
		}
		if h.State != HoldHeld {
			return ErrNotHeld
		}
		_, err = releaseTx(tx, h, reason, now)
		return err
	})
	h, herr := s.HoldByRef(ref)
	if err != nil {
		return h, err
	}
	return h, herr
}

// earnCapped reports whether earn more for seller from buyer would cross the daily or the per-pair cap. With
// heldExcept >= 0 the earn of the seller's credit holds still running (other than hold heldExcept) counts too.
func earnCapped(tx interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}, seller, buyer int64, earn credits.Micro, pol credits.EarnPolicy, now time.Time, heldExcept int64) (bool, error) {
	day := Day(now)
	var heldAll, heldPair credits.Micro
	if heldExcept >= 0 && (pol.MaxPerDay > 0 || pol.PairCap() > 0) {
		rows, err := tx.Query(sellerOpenHolds, seller, heldExcept)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var b, amount, bps int64
			if err := rows.Scan(&b, &amount, &bps); err != nil {
				rows.Close()
				return false, err
			}
			e, _ := credits.Split(credits.Micro(amount), bps)
			heldAll += e
			if b == buyer {
				heldPair += e
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	if pol.MaxPerDay > 0 {
		var total int64
		if err := tx.QueryRow(`SELECT COALESCE(SUM(earned),0) FROM credit_earn_daily WHERE day=? AND seller=?`, day, seller).Scan(&total); err != nil {
			return false, err
		}
		if credits.Micro(total)+heldAll+earn > pol.MaxPerDay {
			return true, nil
		}
	}
	if pc := pol.PairCap(); pc > 0 {
		var pair int64
		if err := tx.QueryRow(`SELECT COALESCE(SUM(earned),0) FROM credit_earn_daily WHERE day=? AND seller=? AND buyer=?`, day, seller, buyer).Scan(&pair); err != nil {
			return false, err
		}
		if credits.Micro(pair)+heldPair+earn > pc {
			return true, nil
		}
	}
	return false, nil
}

// reserveEarnCheck refuses credit hold id (request r) when the seller's earnings are frozen or its earn would
// cross a cap together with the seller's other running credit holds (Reserve, in the same transaction).
func reserveEarnCheck(tx *sql.Tx, id int64, r HoldRequest, pol credits.EarnPolicy, now time.Time) error {
	f, err := frozen(tx, r.Seller, r.NodeKey)
	if err != nil {
		return err
	}
	if f {
		return ErrEarnFrozen
	}
	earn, _ := credits.Split(r.Amount, r.FeeBps)
	capped, err := earnCapped(tx, r.Seller, r.Buyer, earn, pol, now, id)
	if err != nil {
		return err
	}
	if capped {
		return ErrEarnCap
	}
	return nil
}

// frozen reports whether owner's earnings on nodeKey are frozen: an owner-wide freeze, one on the node, or a
// freeze from a failed canary on any of the owner's nodes (it stops new earnings on every key of the owner, a
// re-enrolled device included, until an operator lifts it; only the probed node's lots are frozen).
func frozen(q interface {
	QueryRow(string, ...any) *sql.Row
}, owner, nodeKey int64) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM credit_freezes WHERE owner_id=? AND (node_key=0 OR node_key=? OR ref LIKE 'canary:%') AND lifted_at IS NULL`, owner, nodeKey).Scan(&n)
	return n > 0, err
}

// SettleHold settles a credit hold: spend on the buyer, earn on the seller (pending under pol), fee on the
// platform, and credits.settled, in one transaction. A hold the caps, a shared network, a freeze or the buyer's
// own device rule out is released instead (credits.released, Settled false). A second call for the same ref
// answers ErrNotHeld and changes nothing.
func (s *Store) SettleHold(ref string, st CreditSettlement, pol credits.EarnPolicy, now time.Time) (SettleResult, error) {
	var res SettleResult
	err := s.ledgerTx(func(tx *sql.Tx) error {
		res = SettleResult{}
		h, err := holdTx(tx, ref)
		if err != nil {
			return err
		}
		res.Hold = h
		if h.State != HoldHeld {
			return ErrNotHeld
		}
		if h.SizeClass == "" {
			return errNoCreditHold
		}
		price := min(max(st.Price, 0), h.Remaining())
		earn, fee := credits.Split(price, h.FeeBps)
		reason := ""
		switch {
		case st.Seller == h.Buyer || st.Seller == 0 || price == 0:
			reason = credits.ReleaseOwn
		case st.SameNetwork:
			reason = credits.ReleaseSameNetwork
		}
		if reason == "" {
			f, err := frozen(tx, st.Seller, st.NodeKey)
			if err != nil {
				return err
			}
			if f {
				reason = credits.ReleaseFrozen
			}
		}
		if reason == "" {
			capped, err := earnCapped(tx, st.Seller, h.Buyer, earn, pol, now, -1)
			if err != nil {
				return err
			}
			if capped {
				reason = credits.ReleaseEarnCap
			}
		}
		if reason != "" {
			id, err := releaseTx(tx, h, reason, now)
			if err != nil {
				return err
			}
			res.Reason, res.EventIDs = reason, []string{id}
			return nil
		}
		ms := now.UnixMilli()
		hacc, err := accountID(tx, "holds", 0)
		if err != nil {
			return err
		}
		buyer, err := accountID(tx, "wallet", h.Buyer)
		if err != nil {
			return err
		}
		plat, err := accountID(tx, "platform", 0)
		if err != nil {
			return err
		}
		wait := pol.PendingFor(st.SellerSince, now)
		pending := wait > 0 && earn > 0
		sellerKind := "wallet"
		if pending {
			sellerKind = "pending"
		}
		seller, err := accountID(tx, sellerKind, st.Seller)
		if err != nil {
			return err
		}
		txID, err := postTx(tx, "capture", "capture:"+ref, h.ID, h.Model, ms, []leg{{hacc, -int64(h.Remaining())},
			{buyer, int64(h.Remaining() - price)}, {seller, int64(earn)}, {plat, int64(fee)}})
		if err != nil {
			return err
		}
		at := time.UnixMilli(ms).UTC()
		base := "settle:" + ref
		es := []CreditEntry{{Ref: base + ":spend", Kind: credits.KindSpend, Owner: h.Buyer, Amount: -price, Counterparty: st.Seller}}
		if earn > 0 {
			es = append(es, CreditEntry{Ref: base + ":earn", Kind: credits.KindEarn, Owner: st.Seller, Amount: earn, Counterparty: h.Buyer, NodeKey: st.NodeKey})
		}
		if fee > 0 {
			es = append(es, CreditEntry{Ref: base + ":fee", Kind: credits.KindFee, Owner: credits.PlatformOwner, Amount: fee})
		}
		var until *time.Time
		if pending {
			t := at.Add(wait)
			until = &t
		}
		js := make([]credits.EntryJSON, 0, len(es))
		for i := range es {
			es[i].Model, es[i].SizeClass, es[i].HoldID, es[i].PriceVersion, es[i].CreatedAt = h.Model, h.SizeClass, h.ID, h.PriceVersion, at
			if err := insertEntry(tx, &es[i], txID); err != nil {
				return err
			}
			isEarn := es[i].Kind == credits.KindEarn
			if isEarn && pending {
				if _, err := tx.Exec(`INSERT INTO credit_pending(entry_id,owner_id,node_key,amount,release_at,state) VALUES(?,?,?,?,?,'pending')`,
					es[i].ID, st.Seller, st.NodeKey, int64(earn), until.UnixMilli()); err != nil {
					return err
				}
				es[i].LotState, es[i].AvailableAt = credits.LotPending, until
			} else if isEarn {
				es[i].LotState, es[i].AvailableAt = credits.LotAvailable, &es[i].CreatedAt
			}
			js = append(js, entryJSON(es[i], isEarn && pending))
		}
		if _, err := tx.Exec(`INSERT INTO credit_earn_daily(day,seller,buyer,earned,requests) VALUES(?,?,?,?,1)
			ON CONFLICT(day,seller,buyer) DO UPDATE SET earned=earned+excluded.earned, requests=requests+1`, Day(now), st.Seller, h.Buyer, int64(earn)); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE holds SET state='captured', settled_at=?, seller_owner=?, node=?, listing_id=?, node_key=?, captured=captured+?,
			fee=fee+?, consumed=consumed+1, charged_uses=charged_uses+1 WHERE id=? AND state='held'`,
			ms, st.Seller, st.Node, st.Listing, st.NodeKey, int64(price), int64(fee), h.ID); err != nil {
			return err
		}
		id, err := addCreditEvent(tx, credits.EventSettled, ref, h.Buyer, now, credits.SettledData{Hold: ref, HoldID: h.ID, Source: h.Source,
			Model: h.Model, SizeClass: h.SizeClass, PriceVersion: h.PriceVersion, Price: price, Earn: earn, Fee: fee, Buyer: h.Buyer,
			Seller: st.Seller, Node: st.NodeKey, PendingUntil: until, Entries: js, SettledAt: at})
		if err != nil {
			return err
		}
		res.Settled, res.Price, res.Earn, res.Fee, res.Entries, res.Pending, res.EventIDs = true, price, earn, fee, es, until, []string{id}
		return nil
	})
	if h, herr := s.HoldByRef(ref); herr == nil {
		res.Hold = h
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// CanEarn reports whether seller may earn amount more from buyer today under pol (amount is compared as is: the
// price, which is at least the earn), and if not which credits.Release* reason applies (frozen or earn_cap).
func (s *Store) CanEarn(seller, buyer, nodeKey int64, amount credits.Micro, pol credits.EarnPolicy, now time.Time) (bool, string, error) {
	f, err := frozen(s.db, seller, nodeKey)
	if err != nil {
		return false, "", err
	}
	if f {
		return false, credits.ReleaseFrozen, nil
	}
	capped, err := earnCapped(s.db, seller, buyer, amount, pol, now, -1)
	if err != nil {
		return false, "", err
	}
	if capped {
		return false, credits.ReleaseEarnCap, nil
	}
	return true, "", nil
}

// SellerNode is a seller's node in MayEarn.
type SellerNode struct{ Seller, NodeKey int64 }

const (
	sellersEarned = `SELECT seller, SUM(earned), SUM(CASE WHEN buyer=? THEN earned ELSE 0 END) FROM credit_earn_daily
		WHERE day=? AND seller IN (SELECT value FROM json_each(?)) GROUP BY seller`
	// node key 0: every node of the owner
	sellersFrozen = `SELECT owner_id, CASE WHEN ref LIKE 'canary:%' THEN 0 ELSE node_key END FROM credit_freezes
		WHERE lifted_at IS NULL AND owner_id IN (SELECT value FROM json_each(?))`
)

// MayEarn is CanEarn for many nodes, each at the amount in the same place, with two queries however many there are; the
// answers are in the order of at. It only chooses what is offered: Reserve checks the node again in its transaction.
func (s *Store) MayEarn(buyer int64, at []SellerNode, amounts []credits.Micro, pol credits.EarnPolicy, now time.Time) ([]bool, error) {
	ids := make([]int64, len(at))
	for i, n := range at {
		ids[i] = n.Seller
	}
	sellers, _ := json.Marshal(ids)
	type sums struct{ total, pair credits.Micro }
	earned, frozen := map[int64]sums{}, map[SellerNode]bool{}
	rows, err := s.db.Query(sellersEarned, buyer, Day(now), string(sellers))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var seller, total, pair int64
		if err := rows.Scan(&seller, &total, &pair); err != nil {
			return nil, err
		}
		earned[seller] = sums{credits.Micro(total), credits.Micro(pair)}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fr, err := s.db.Query(sellersFrozen, string(sellers))
	if err != nil {
		return nil, err
	}
	defer fr.Close()
	for fr.Next() {
		var n SellerNode
		if err := fr.Scan(&n.Seller, &n.NodeKey); err != nil {
			return nil, err
		}
		frozen[n] = true
	}
	if err := fr.Err(); err != nil {
		return nil, err
	}
	out := make([]bool, len(at))
	pairCap := pol.PairCap()
	for i, n := range at {
		e, amount := earned[n.Seller], amounts[i]
		out[i] = !frozen[n] && !frozen[SellerNode{n.Seller, 0}] &&
			(pol.MaxPerDay <= 0 || e.total+amount <= pol.MaxPerDay) && (pairCap <= 0 || e.pair+amount <= pairCap)
	}
	return out, nil
}

// Frozen reports whether the owner's earnings, or the node's, are under a freeze.
func (s *Store) Frozen(owner, nodeKey int64) (bool, error) { return frozen(s.db, owner, nodeKey) }

// --- balances and history ---

// balanceCols are an owner's available, held, pending and frozen credits (o.id is the owner). entriesCol is the sum
// of all entries the owner ever had: only reconciliation needs it, and it costs more with every request.
const balanceCols = `COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='wallet' AND a.owner_id=o.id),0),
	COALESCE((SELECT SUM(amount-captured) FROM ` + openHolds + ` WHERE h.buyer_owner=o.id AND h.state='held'),0),
	COALESCE((SELECT SUM(amount) FROM credit_pending p WHERE p.owner_id=o.id AND p.state='pending'),0),
	COALESCE((SELECT SUM(amount) FROM credit_pending p WHERE p.owner_id=o.id AND p.state='frozen'),0)`

const entriesCol = `COALESCE((SELECT SUM(amount) FROM credit_entries e WHERE e.owner_id=o.id),0)`

const balanceSelect = `SELECT o.id, ` + balanceCols + `, 0 FROM owners o WHERE o.id=?`

func scanBalance(row interface{ Scan(...any) error }) (CreditBalance, error) {
	var b CreditBalance
	var av, held, pend, fr, ent int64
	if err := row.Scan(&b.Owner, &av, &held, &pend, &fr, &ent); err != nil {
		return b, err
	}
	b.Available, b.Held, b.Pending, b.Frozen, b.Entries = credits.Micro(av), credits.Micro(held), credits.Micro(pend), credits.Micro(fr), credits.Micro(ent)
	return b, nil
}

// CreditSummary is owner's balance at now; sql.ErrNoRows when there is no such owner.
func (s *Store) CreditSummary(owner int64, pol credits.EarnPolicy, now time.Time) (CreditSummary, error) {
	b, err := scanBalance(s.db.QueryRow(balanceSelect, owner))
	if err != nil {
		return CreditSummary{Owner: owner}, err
	}
	sum := CreditSummary{Owner: owner, Available: b.Available, Held: b.Held, Pending: b.Pending, Frozen: b.Frozen, EarnCap: max(pol.MaxPerDay, 0)}
	var next sql.NullInt64
	var today int64
	if b.Pending > 0 { // without lots of its own the query would walk those of every owner
		if err := s.db.QueryRow(`SELECT MIN(release_at) FROM credit_pending WHERE owner_id=? AND state='pending'`, owner).Scan(&next); err != nil {
			return sum, err
		}
	}
	if next.Valid {
		t := time.UnixMilli(next.Int64).UTC()
		sum.NextAvailableAt = &t
	}
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(earned),0) FROM credit_earn_daily WHERE day=? AND seller=?`, Day(now), owner).Scan(&today); err != nil {
		return sum, err
	}
	sum.EarnedToday = credits.Micro(today)
	return sum, nil
}

// CreditEntries are owner's entries, newest first, with ids below before (0 = from the newest); limit 1..200
// (50 when 0 or less).
func (s *Store) CreditEntries(owner, before int64, limit int) ([]CreditEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	if before <= 0 {
		before = math.MaxInt64
	}
	return entriesQuery(s.db, `e.owner_id=? AND e.id<? ORDER BY e.id DESC LIMIT ?`, owner, before, limit)
}

// CreditEntriesAfter is the operator's feed of entries with ids above after, oldest first (owner AllOwners =
// every owner); limit 1..1000 (500 when 0 or less).
func (s *Store) CreditEntriesAfter(after int64, limit int, owner int64) ([]CreditEntry, error) {
	if limit <= 0 {
		limit = 500
	}
	limit = min(limit, 1000)
	if owner == AllOwners {
		return entriesQuery(s.db, `e.id>? ORDER BY e.id LIMIT ?`, after, limit)
	}
	return entriesQuery(s.db, `e.id>? AND e.owner_id=? ORDER BY e.id LIMIT ?`, after, owner, limit)
}

// CreditDaily is owner's spend per UTC day and model, and earnings per UTC day, node and model, since since,
// newest day first.
func (s *Store) CreditDaily(owner int64, since time.Time) (CreditDaily, error) {
	out := CreditDaily{Spend: []CreditSpendDay{}, Earn: []CreditEarnDay{}}
	rows, err := s.db.Query(`SELECT strftime('%Y-%m-%d', created_at/1000, 'unixepoch') d, model, COUNT(*), -SUM(amount) FROM credit_entries
		WHERE kind='spend' AND owner_id=? AND created_at>=? GROUP BY d, model ORDER BY d DESC, model`, owner, since.UnixMilli())
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r CreditSpendDay
		var spent int64
		if err := rows.Scan(&r.Day, &r.Model, &r.Requests, &spent); err != nil {
			rows.Close()
			return out, err
		}
		r.Spent = credits.Micro(spent)
		out.Spend = append(out.Spend, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = s.db.Query(`SELECT strftime('%Y-%m-%d', e.created_at/1000, 'unixepoch') d, COALESCE(k.name,''), e.model, COUNT(*), SUM(e.amount),
		COALESCE(SUM((SELECT f.amount FROM credit_entries f WHERE f.ref=substr(e.ref,1,length(e.ref)-4)||'fee')),0)
		FROM credit_entries e LEFT JOIN keys k ON e.node_key<>0 AND k.id=e.node_key
		WHERE e.kind='earn' AND e.owner_id=? AND e.created_at>=? GROUP BY d, k.name, e.model ORDER BY d DESC, k.name, e.model`, owner, since.UnixMilli())
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r CreditEarnDay
		var earned, fee int64
		if err := rows.Scan(&r.Day, &r.Node, &r.Model, &r.Requests, &earned, &fee); err != nil {
			return out, err
		}
		r.Earned, r.Fee = credits.Micro(earned), credits.Micro(fee)
		out.Earn = append(out.Earn, r)
	}
	return out, rows.Err()
}

// CreditBalances are owners' balances with owner ids above after, in id order; the platform (owner 0: its fee
// account as available) comes first when after is below 0. limit 1..1000 (500 when 0 or less).
func (s *Store) CreditBalances(after int64, limit int) ([]CreditBalance, error) {
	if limit <= 0 {
		limit = 500
	}
	limit = min(limit, 1000)
	out := []CreditBalance{}
	if after < 0 {
		var plat, ent int64
		if err := s.db.QueryRow(`SELECT COALESCE((SELECT balance FROM ledger_accounts WHERE kind='platform' AND owner_id=0),0),
			COALESCE((SELECT SUM(amount) FROM credit_entries WHERE owner_id=0),0)`).Scan(&plat, &ent); err != nil {
			return nil, err
		}
		out = append(out, CreditBalance{Owner: credits.PlatformOwner, Available: credits.Micro(plat), Entries: credits.Micro(ent)})
		limit--
		after = 0
	}
	if limit <= 0 {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT o.id, `+balanceCols+`, `+entriesCol+` FROM owners o WHERE o.id>? ORDER BY o.id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBalance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// CreditTotals are the hub-wide sums for the admin status: credits ever issued (grants and adjustments), open
// holds, pending (and frozen) earnings, and the platform's fees.
func (s *Store) CreditTotals() (issued, held, pending, platform credits.Micro, err error) {
	var iss, h, p, pl int64
	err = s.db.QueryRow(`SELECT -COALESCE((SELECT balance FROM ledger_accounts WHERE kind='issuance'),0),
		COALESCE((SELECT balance FROM ledger_accounts WHERE kind='holds'),0),
		COALESCE((SELECT SUM(balance) FROM ledger_accounts WHERE kind='pending'),0),
		COALESCE((SELECT balance FROM ledger_accounts WHERE kind='platform'),0)`).Scan(&iss, &h, &p, &pl)
	return credits.Micro(iss), credits.Micro(h), credits.Micro(p), credits.Micro(pl), err
}

// NodeKeyByName is the id and owner of the node key named name (the active one, else the newest revoked one);
// sql.ErrNoRows when there is none.
func (s *Store) NodeKeyByName(name string) (id, owner int64, err error) {
	err = s.db.QueryRow(`SELECT id, owner_id FROM keys WHERE name=? AND kind='node' ORDER BY revoked_at IS NOT NULL, id DESC LIMIT 1`, name).Scan(&id, &owner)
	return id, owner, err
}

// --- grants and adjustments ---

func entryByRef(tx *sql.Tx, ref string) (CreditEntry, bool, error) {
	e, err := scanEntry(tx.QueryRow(entrySelect+` WHERE e.ref=?`, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	return e, err == nil, err
}

func grantTx(tx *sql.Tx, g CreditGrant, now time.Time) (CreditEntry, bool, error) {
	ref := "grant:" + g.Ref
	if e, ok, err := entryByRef(tx, ref); err != nil || ok {
		return e, ok, err
	}
	iss, err := accountID(tx, "issuance", 0)
	if err != nil {
		return CreditEntry{}, false, err
	}
	w, err := accountID(tx, "wallet", g.Owner)
	if err != nil {
		return CreditEntry{}, false, err
	}
	txID, err := postTx(tx, "grant", ref, 0, g.Memo, now.UnixMilli(), []leg{{iss, -int64(g.Amount)}, {w, int64(g.Amount)}})
	if errors.Is(err, ErrDuplicate) { // a grant recorded before the credits ledger existed (covered by the opening balance)
		return CreditEntry{Ref: ref, Kind: credits.KindGrant, Owner: g.Owner}, true, nil
	}
	if err != nil {
		return CreditEntry{}, false, err
	}
	e := CreditEntry{Ref: ref, Kind: credits.KindGrant, Owner: g.Owner, Amount: g.Amount, Tag: g.Tag, Memo: g.Memo, Actor: g.Actor, CreatedAt: now}
	if err := insertEntry(tx, &e, txID); err != nil {
		return e, false, err
	}
	_, err = addCreditEvent(tx, credits.EventGranted, ref, g.Owner, now, credits.GrantedData{Entry: entryJSON(e, false), Ref: g.Ref, Tag: g.Tag,
		Memo: g.Memo, Actor: g.Actor})
	return e, false, err
}

// GrantCredits records a grant from the issuance account into owner's wallet; the bool is true when ref was
// applied before (nothing changed; the stored entry is returned). sql.ErrNoRows for an unknown owner.
func (s *Store) GrantCredits(g CreditGrant, now time.Time) (CreditEntry, bool, error) {
	if err := checkText("ref", g.Ref, 128); err != nil {
		return CreditEntry{}, false, err
	}
	if err := checkAmount(g.Amount, false); err != nil {
		return CreditEntry{}, false, err
	}
	if g.Tag == "" {
		g.Tag = credits.TagOperator
	}
	if len(g.Tag) > 32 || len(g.Memo) > 200 || len(g.Actor) > 200 {
		return CreditEntry{}, false, inputErr("tag at most 32, memo and actor at most 200 characters")
	}
	var e CreditEntry
	var dup bool
	err := s.ledgerTx(func(tx *sql.Tx) error {
		if err := ownerExists(tx, g.Owner); err != nil {
			return err
		}
		var err error
		e, dup, err = grantTx(tx, g, now)
		return err
	})
	return e, dup, err
}

// AdjustCredits records a signed operator correction of owner's available balance against issuance. A negative
// one beyond the available balance is ErrInsufficient. The bool is true when ref was applied before.
func (s *Store) AdjustCredits(a CreditAdjustment, now time.Time) ([]CreditEntry, bool, error) {
	if err := checkText("ref", a.Ref, 128); err != nil {
		return nil, false, err
	}
	if err := checkText("reason", a.Reason, 200); err != nil {
		return nil, false, err
	}
	if err := checkText("actor", a.Actor, 200); err != nil {
		return nil, false, err
	}
	if err := checkAmount(a.Amount, true); err != nil {
		return nil, false, err
	}
	var out []CreditEntry
	var dup bool
	err := s.ledgerTx(func(tx *sql.Tx) error {
		ref := "adjust:" + a.Ref + ":1"
		if e, ok, err := entryByRef(tx, ref); err != nil || ok {
			out, dup = []CreditEntry{e}, ok
			return err
		}
		if _, used, err := entryByRef(tx, "reverse:"+a.Ref+":1"); err != nil || used {
			if used {
				return ErrRefConflict
			}
			return err
		}
		if err := ownerExists(tx, a.Owner); err != nil {
			return err
		}
		iss, err := accountID(tx, "issuance", 0)
		if err != nil {
			return err
		}
		w, err := accountID(tx, "wallet", a.Owner)
		if err != nil {
			return err
		}
		txID, err := postTx(tx, "adjust", "adjust:"+a.Ref, 0, a.Reason, now.UnixMilli(), []leg{{iss, -int64(a.Amount)}, {w, int64(a.Amount)}})
		if err != nil {
			return err
		}
		e := CreditEntry{Ref: ref, Kind: credits.KindAdjustment, Owner: a.Owner, Amount: a.Amount, Reason: a.Reason, Actor: a.Actor, CreatedAt: now}
		if err := insertEntry(tx, &e, txID); err != nil {
			return err
		}
		out = []CreditEntry{e}
		_, err = addCreditEvent(tx, credits.EventAdjusted, a.Ref, a.Owner, now, credits.AdjustedData{Ref: a.Ref, Reason: a.Reason, Actor: a.Actor,
			Entries: []credits.EntryJSON{entryJSON(e, false)}})
		return err
	})
	return out, dup, err
}

// ReverseEarn reverses a settlement whose earn is still pending or frozen (ErrNotReversible otherwise): the
// seller loses the earn (from its pending account), the platform the fee, and the buyer gets the price back, as
// three adjustment entries in one ledger_tx (kind reverse). sql.ErrNoRows for an unknown entry.
func (s *Store) ReverseEarn(r CreditReversal, now time.Time) ([]CreditEntry, bool, error) {
	if err := checkText("ref", r.Ref, 128); err != nil {
		return nil, false, err
	}
	if err := checkText("reason", r.Reason, 200); err != nil {
		return nil, false, err
	}
	if err := checkText("actor", r.Actor, 200); err != nil {
		return nil, false, err
	}
	var out []CreditEntry
	var dup bool
	err := s.ledgerTx(func(tx *sql.Tx) error {
		prefix := "reverse:" + r.Ref + ":"
		if _, ok, err := entryByRef(tx, prefix+"1"); err != nil || ok {
			if ok {
				out, err = entriesQuery(tx, `e.ref IN (?,?,?) ORDER BY e.id`, prefix+"1", prefix+"2", prefix+"3")
				dup = true
			}
			return err
		}
		if _, used, err := entryByRef(tx, "adjust:"+r.Ref+":1"); err != nil || used {
			if used {
				return ErrRefConflict
			}
			return err
		}
		earn, err := scanEntry(tx.QueryRow(entrySelect+` WHERE e.id=?`, r.Entry))
		if err != nil {
			return err
		}
		if earn.Kind != credits.KindEarn || (earn.LotState != credits.LotPending && earn.LotState != credits.LotFrozen) {
			return ErrNotReversible
		}
		base := strings.TrimSuffix(earn.Ref, ":earn")
		spend, ok, err := entryByRef(tx, base+":spend")
		if err != nil {
			return err
		}
		if !ok || spend.Amount >= 0 {
			return ErrNotReversible
		}
		price := -spend.Amount
		fee := price - earn.Amount
		if fee < 0 {
			return fmt.Errorf("credits: settlement %s does not balance", base)
		}
		pend, err := accountID(tx, "pending", earn.Owner)
		if err != nil {
			return err
		}
		plat, err := accountID(tx, "platform", 0)
		if err != nil {
			return err
		}
		buyer, err := accountID(tx, "wallet", spend.Owner)
		if err != nil {
			return err
		}
		txID, err := postTx(tx, "reverse", "reverse:"+r.Ref, earn.HoldID, r.Reason, now.UnixMilli(),
			[]leg{{pend, -int64(earn.Amount)}, {plat, -int64(fee)}, {buyer, int64(price)}})
		if err != nil {
			return err
		}
		es := []CreditEntry{{Ref: prefix + "1", Owner: earn.Owner, Amount: -earn.Amount, Counterparty: spend.Owner, NodeKey: earn.NodeKey}}
		if fee > 0 {
			es = append(es, CreditEntry{Ref: prefix + "2", Owner: credits.PlatformOwner, Amount: -fee})
		}
		es = append(es, CreditEntry{Ref: prefix + "3", Owner: spend.Owner, Amount: price, Counterparty: earn.Owner})
		js := make([]credits.EntryJSON, 0, len(es))
		for i := range es {
			es[i].Kind, es[i].Model, es[i].SizeClass, es[i].HoldID, es[i].PriceVersion = credits.KindAdjustment, earn.Model, earn.SizeClass, earn.HoldID, earn.PriceVersion
			es[i].Reason, es[i].Actor, es[i].Reverses, es[i].CreatedAt = r.Reason, r.Actor, earn.ID, now
			if err := insertEntry(tx, &es[i], txID); err != nil {
				return err
			}
			js = append(js, entryJSON(es[i], false))
		}
		if _, err := tx.Exec(`UPDATE credit_pending SET state='reversed', done_at=? WHERE entry_id=? AND state IN ('pending','frozen')`, now.UnixMilli(), earn.ID); err != nil {
			return err
		}
		out = es
		_, err = addCreditEvent(tx, credits.EventAdjusted, r.Ref, earn.Owner, now, credits.AdjustedData{Ref: r.Ref, Reason: r.Reason, Actor: r.Actor,
			Reverses: earn.ID, Entries: js})
		return err
	})
	return out, dup, err
}

// --- freezes ---

const freezeSelect = `SELECT f.id,f.ref,f.owner_id,f.node_key,COALESCE(k.name,''),f.reason,f.actor,f.created_at,f.lifted_at,f.lifted_by
	FROM credit_freezes f LEFT JOIN keys k ON f.node_key<>0 AND k.id=f.node_key`

func scanFreeze(row interface{ Scan(...any) error }) (CreditFreezeRow, error) {
	var f CreditFreezeRow
	var created int64
	var lifted sql.NullInt64
	if err := row.Scan(&f.ID, &f.Ref, &f.Owner, &f.NodeKey, &f.Node, &f.Reason, &f.Actor, &created, &lifted, &f.LiftedBy); err != nil {
		return f, err
	}
	f.CreatedAt = time.UnixMilli(created).UTC()
	if lifted.Valid {
		t := time.UnixMilli(lifted.Int64).UTC()
		f.LiftedAt = &t
	}
	return f, nil
}

func freezeTx(tx *sql.Tx, f CreditFreeze, now time.Time) (CreditFreezeRow, bool, error) {
	if row, err := scanFreeze(tx.QueryRow(freezeSelect+` WHERE f.ref=?`, f.Ref)); err == nil {
		return row, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return row, false, err
	}
	if err := ownerExists(tx, f.Owner); err != nil {
		return CreditFreezeRow{}, false, err
	}
	if f.NodeKey != 0 {
		var o int64
		if err := tx.QueryRow(`SELECT owner_id FROM keys WHERE id=? AND kind='node'`, f.NodeKey).Scan(&o); err != nil {
			return CreditFreezeRow{}, false, err
		}
		if o != f.Owner {
			return CreditFreezeRow{}, false, sql.ErrNoRows
		}
	}
	res, err := tx.Exec(`INSERT INTO credit_freezes(ref,owner_id,node_key,reason,actor,created_at) VALUES(?,?,?,?,?,?)`,
		f.Ref, f.Owner, f.NodeKey, f.Reason, f.Actor, now.UnixMilli())
	if err != nil {
		return CreditFreezeRow{}, false, err
	}
	id, _ := res.LastInsertId()
	var lots int
	var amount int64
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(amount),0) FROM credit_pending WHERE owner_id=? AND state='pending' AND (?=0 OR node_key=?)`,
		f.Owner, f.NodeKey, f.NodeKey).Scan(&lots, &amount); err != nil {
		return CreditFreezeRow{}, false, err
	}
	if _, err := tx.Exec(`UPDATE credit_pending SET state='frozen', freeze_id=? WHERE owner_id=? AND state='pending' AND (?=0 OR node_key=?)`,
		id, f.Owner, f.NodeKey, f.NodeKey); err != nil {
		return CreditFreezeRow{}, false, err
	}
	row, err := scanFreeze(tx.QueryRow(freezeSelect+` WHERE f.id=?`, id))
	if err != nil {
		return row, false, err
	}
	_, err = addCreditEvent(tx, credits.EventFrozen, f.Ref, f.Owner, now, credits.FreezeData{Freeze: id, Ref: f.Ref, Node: f.NodeKey, Reason: f.Reason,
		Actor: f.Actor, Lots: lots, Amount: credits.Micro(amount), At: now.UTC()})
	return row, false, err
}

// FreezeCredits places a freeze on an owner (NodeKey 0) or one of its nodes and freezes the matching pending
// lots (credits.frozen). The bool is true when ref was applied before. sql.ErrNoRows for an unknown owner or a
// node key that is not the owner's.
func (s *Store) FreezeCredits(f CreditFreeze, now time.Time) (CreditFreezeRow, bool, error) {
	if err := checkText("ref", f.Ref, 128); err != nil {
		return CreditFreezeRow{}, false, err
	}
	if err := checkText("reason", f.Reason, 200); err != nil {
		return CreditFreezeRow{}, false, err
	}
	if err := checkText("actor", f.Actor, 200); err != nil {
		return CreditFreezeRow{}, false, err
	}
	var row CreditFreezeRow
	var dup bool
	err := s.ledgerTx(func(tx *sql.Tx) error {
		var err error
		row, dup, err = freezeTx(tx, f, now)
		return err
	})
	return row, dup, err
}

// LiftFreeze lifts freeze id: its lots go back to pending (and mature on the next sweep when due) unless another
// active freeze still covers them, and credits.unfrozen is recorded. Lifting a lifted freeze changes nothing.
// sql.ErrNoRows when there is no such freeze.
func (s *Store) LiftFreeze(id int64, actor string, now time.Time) (CreditFreezeRow, error) {
	if err := checkText("actor", actor, 200); err != nil {
		return CreditFreezeRow{}, err
	}
	var row CreditFreezeRow
	err := s.ledgerTx(func(tx *sql.Tx) error {
		f, err := scanFreeze(tx.QueryRow(freezeSelect+` WHERE f.id=?`, id))
		if err != nil {
			return err
		}
		if f.LiftedAt != nil {
			row = f
			return nil
		}
		if _, err := tx.Exec(`UPDATE credit_freezes SET lifted_at=?, lifted_by=? WHERE id=?`, now.UnixMilli(), actor, id); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT entry_id, node_key, amount FROM credit_pending WHERE freeze_id=? AND state='frozen'`, id)
		if err != nil {
			return err
		}
		type lot struct{ entry, node, amount int64 }
		var ls []lot
		for rows.Next() {
			var l lot
			if err := rows.Scan(&l.entry, &l.node, &l.amount); err != nil {
				rows.Close()
				return err
			}
			ls = append(ls, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		lots, amount := 0, int64(0)
		for _, l := range ls {
			var other int64
			err := tx.QueryRow(`SELECT id FROM credit_freezes WHERE owner_id=? AND (node_key=0 OR node_key=?) AND lifted_at IS NULL ORDER BY id LIMIT 1`,
				f.Owner, l.node).Scan(&other)
			switch {
			case err == nil:
				if _, err := tx.Exec(`UPDATE credit_pending SET freeze_id=? WHERE entry_id=?`, other, l.entry); err != nil {
					return err
				}
			case errors.Is(err, sql.ErrNoRows):
				if _, err := tx.Exec(`UPDATE credit_pending SET state='pending', freeze_id=0 WHERE entry_id=?`, l.entry); err != nil {
					return err
				}
				lots, amount = lots+1, amount+l.amount
			default:
				return err
			}
		}
		row, err = scanFreeze(tx.QueryRow(freezeSelect+` WHERE f.id=?`, id))
		if err != nil {
			return err
		}
		_, err = addCreditEvent(tx, credits.EventUnfrozen, strconv.FormatInt(id, 10), f.Owner, now, credits.FreezeData{Freeze: id, Ref: f.Ref,
			Node: f.NodeKey, Reason: f.Reason, Actor: actor, Lots: lots, Amount: credits.Micro(amount), At: now.UTC()})
		return err
	})
	return row, err
}

// CreditFreezes lists freezes, newest first, the active ones only when active; limit 1..1000 (100 when 0 or less).
func (s *Store) CreditFreezes(active bool, limit int) ([]CreditFreezeRow, error) {
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	where := `1=1`
	if active {
		where = `f.lifted_at IS NULL`
	}
	rows, err := s.db.Query(freezeSelect+` WHERE `+where+` ORDER BY f.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CreditFreezeRow{}
	for rows.Next() {
		f, err := scanFreeze(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// --- canary ---

const canarySelect = `SELECT c.id,c.ref,c.node_key,COALESCE(k.name,''),c.owner_id,c.model,c.ok,c.latency_ms,c.reason,c.freeze_id,c.created_at
	FROM credit_canary c LEFT JOIN keys k ON k.id=c.node_key`

func scanCanary(row interface{ Scan(...any) error }) (CanaryRow, error) {
	var c CanaryRow
	var ok int
	var created int64
	if err := row.Scan(&c.ID, &c.Ref, &c.NodeKey, &c.Node, &c.Owner, &c.Model, &ok, &c.LatencyMS, &c.Reason, &c.Freeze, &created); err != nil {
		return c, err
	}
	c.OK, c.CreatedAt = ok == 1, time.UnixMilli(created).UTC()
	return c, nil
}

// RecordCanary stores a canary result for a node key (its owner from the key). A failed one freezes the node in
// the same transaction (ref canary:<ref>, actor canary). The bool is true when ref was recorded before.
// sql.ErrNoRows for an unknown node key.
func (s *Store) RecordCanary(c CanaryResult, now time.Time) (CanaryRow, bool, error) {
	if err := checkText("ref", c.Ref, 128); err != nil {
		return CanaryRow{}, false, err
	}
	if err := checkText("model", c.Model, 200); err != nil {
		return CanaryRow{}, false, err
	}
	if len(c.Reason) > 200 || c.LatencyMS < 0 || math.IsNaN(c.LatencyMS) || math.IsInf(c.LatencyMS, 0) {
		return CanaryRow{}, false, inputErr("reason at most 200 characters, latencyMs 0 or more")
	}
	var row CanaryRow
	var dup bool
	err := s.ledgerTx(func(tx *sql.Tx) error {
		if r, err := scanCanary(tx.QueryRow(canarySelect+` WHERE c.ref=?`, c.Ref)); err == nil {
			row, dup = r, true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var owner int64
		if err := tx.QueryRow(`SELECT owner_id FROM keys WHERE id=? AND kind='node'`, c.NodeKey).Scan(&owner); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO credit_canary(ref,node_key,owner_id,model,ok,latency_ms,reason,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			c.Ref, c.NodeKey, owner, c.Model, boolInt(c.OK), c.LatencyMS, c.Reason, now.UnixMilli())
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		var freeze int64
		if !c.OK {
			reason := c.Reason
			if reason == "" {
				reason = "canary probe failed"
			}
			f, _, err := freezeTx(tx, CreditFreeze{Owner: owner, NodeKey: c.NodeKey, Ref: "canary:" + c.Ref, Reason: reason, Actor: "canary"}, now)
			if err != nil {
				return err
			}
			freeze = f.ID
			if _, err := tx.Exec(`UPDATE credit_canary SET freeze_id=? WHERE id=?`, freeze, id); err != nil {
				return err
			}
		}
		row, err = scanCanary(tx.QueryRow(canarySelect+` WHERE c.id=?`, id))
		if err != nil {
			return err
		}
		_, err = addCreditEvent(tx, credits.EventCanary, c.Ref, owner, now, credits.CanaryData{Result: id, Node: c.NodeKey, Model: c.Model, OK: c.OK,
			LatencyMS: c.LatencyMS, Reason: c.Reason, Freeze: freeze})
		return err
	})
	return row, dup, err
}

// CanaryResults are the newest canary results; limit 1..1000 (100 when 0 or less).
func (s *Store) CanaryResults(limit int) ([]CanaryRow, error) {
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	rows, err := s.db.Query(canarySelect+` ORDER BY c.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CanaryRow{}
	for rows.Next() {
		c, err := scanCanary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- maturing ---

// MaturePending makes pending lots due at now available (pending account → wallet, ledger_tx mature), at most
// limit per call (1000 when 0 or less), and records credits.available for each. Frozen lots wait. It returns how
// many lots matured.
func (s *Store) MaturePending(now time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 1000
	}
	n := 0
	err := s.ledgerTx(func(tx *sql.Tx) error {
		n = 0
		rows, err := tx.Query(`SELECT entry_id, owner_id, amount FROM credit_pending WHERE state='pending' AND release_at<=? ORDER BY release_at, entry_id LIMIT ?`,
			now.UnixMilli(), limit)
		if err != nil {
			return err
		}
		type lot struct{ entry, owner, amount int64 }
		var ls []lot
		for rows.Next() {
			var l lot
			if err := rows.Scan(&l.entry, &l.owner, &l.amount); err != nil {
				rows.Close()
				return err
			}
			ls = append(ls, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, l := range ls {
			pend, err := accountID(tx, "pending", l.owner)
			if err != nil {
				return err
			}
			w, err := accountID(tx, "wallet", l.owner)
			if err != nil {
				return err
			}
			id := strconv.FormatInt(l.entry, 10)
			if err := post(tx, "mature", "mature:"+id, 0, "", now.UnixMilli(), []leg{{pend, -l.amount}, {w, l.amount}}); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE credit_pending SET state='available', done_at=? WHERE entry_id=?`, now.UnixMilli(), l.entry); err != nil {
				return err
			}
			if _, err := addCreditEvent(tx, credits.EventAvailable, id, l.owner, now, credits.AvailableData{Entry: l.entry, Amount: credits.Micro(l.amount),
				AvailableAt: now.UTC()}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// --- check ---

// CreditCheck verifies the credits ledger against the double-entry ledger: LedgerCheck, then for every owner the
// sum of its entries equals available + held + pending + frozen, the platform's entries (fees, less reversed
// fees) equal the platform account, and every owner's open lots equal its pending account.
func (s *Store) CreditCheck() error { return s.readTx(creditCheck) }

func creditCheck(tx *sql.Tx) error {
	if err := ledgerCheck(tx); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT o.id, ` + balanceCols + `, ` + entriesCol + ` FROM (SELECT id FROM owners UNION SELECT owner_id FROM credit_entries WHERE owner_id<>0
		UNION SELECT owner_id FROM ledger_accounts WHERE kind IN ('wallet','pending') UNION SELECT buyer_owner FROM holds WHERE state='held') o ORDER BY o.id`)
	if err != nil {
		return err
	}
	var bad []string
	for rows.Next() {
		b, err := scanBalance(rows)
		if err != nil {
			rows.Close()
			return err
		}
		if b.Entries != b.Available+b.Held+b.Pending+b.Frozen {
			bad = append(bad, fmt.Sprintf("owner %d: entries %s, balance %s", b.Owner, b.Entries, b.Available+b.Held+b.Pending+b.Frozen))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(bad) > 0 {
		return fmt.Errorf("credits: %d owners differ from their entries (%s)", len(bad), strings.Join(bad[:min(len(bad), 5)], "; "))
	}
	var plat, fees int64
	if err := tx.QueryRow(`SELECT COALESCE((SELECT balance FROM ledger_accounts WHERE kind='platform' AND owner_id=0),0),
		COALESCE((SELECT SUM(amount) FROM credit_entries WHERE owner_id=0),0)`).Scan(&plat, &fees); err != nil {
		return err
	}
	if plat != fees {
		return fmt.Errorf("credits: platform account %s, platform entries %s", credits.Micro(plat), credits.Micro(fees))
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM (SELECT owner_id FROM credit_pending UNION SELECT owner_id FROM ledger_accounts WHERE kind='pending') o
		WHERE COALESCE((SELECT SUM(amount) FROM credit_pending p WHERE p.owner_id=o.owner_id AND p.state IN ('pending','frozen')),0)
		   <> COALESCE((SELECT balance FROM ledger_accounts a WHERE a.kind='pending' AND a.owner_id=o.owner_id),0)`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("credits: %d owners' open lots differ from their pending account", n)
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM (SELECT entry_id FROM credit_pending p LEFT JOIN credit_entries e ON e.id=p.entry_id
		WHERE e.id IS NULL OR e.kind<>'earn' OR e.amount<>p.amount OR e.owner_id<>p.owner_id)`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("credits: %d lots differ from their earn entries", n)
	}
	return nil
}

// --- retention ---

// PruneCreditDetail applies the ledger's pair-level retention (docs/CREDITS.md): entries older than days lose
// their counterparty, the reports of them go with it, and the per-pair daily earn counters older than days are deleted
// (the caps need only today; the owner's own entries keep the totals). It returns the entries cut and the counter rows
// deleted; days 0 or less keeps everything.
func (s *Store) PruneCreditDetail(days int, now time.Time) (entries, pairs int64, err error) {
	if days <= 0 {
		return 0, 0, nil
	}
	cut := now.AddDate(0, 0, -days)
	err = s.ledgerTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE credit_entries SET counterparty=0 WHERE counterparty<>0 AND created_at<?`, cut.UnixMilli())
		if err != nil {
			return err
		}
		entries, _ = res.RowsAffected()
		if _, err := tx.Exec(`DELETE FROM credit_reports WHERE NOT EXISTS (SELECT 1 FROM credit_entries e WHERE e.id=entry_id AND e.counterparty<>0)`); err != nil {
			return err
		}
		res, err = tx.Exec(`DELETE FROM credit_earn_daily WHERE day<?`, Day(cut))
		if err != nil {
			return err
		}
		pairs, _ = res.RowsAffected()
		return nil
	})
	return entries, pairs, err
}
