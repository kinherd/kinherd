// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// Reports of uses between two accounts (docs/CREDITS.md, "Reports"). A row names the reporter's own entry; the rest is
// read from the ledger. It goes when the entry loses its other account (PruneCreditDetail) and with the reporter's
// account (DeleteAccount). AUTOINCREMENT: the id is the operator's cursor.
const creditReportsSchema = `
CREATE TABLE IF NOT EXISTS credit_reports (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  entry_id   INTEGER NOT NULL UNIQUE,
  owner_id   INTEGER NOT NULL,
  reason     TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS credit_reports_owner ON credit_reports(owner_id, created_at);
`

// ErrReportLimit refuses a report over credits.ReportsPerDay.
var ErrReportLimit = errors.New("credits: too many reports today")

// reportSelect needs the other account of the entry: without it there is nothing to report.
const reportSelect = `SELECT r.id,e.id,e.kind,COALESCE(r.reason,''),e.model,e.size_class,abs(e.amount),e.owner_id,e.counterparty,
	COALESCE(earn.node_key,0),COALESCE(earn.id,0),COALESCE(r.created_at,0)
	FROM credit_entries e LEFT JOIN credit_reports r ON r.entry_id=e.id
	LEFT JOIN credit_entries earn ON earn.ref=CASE e.kind WHEN 'spend' THEN substr(e.ref,1,length(e.ref)-5)||'earn' ELSE e.ref END
	WHERE e.kind IN ('spend','earn') AND e.counterparty<>0`

const reportList = reportSelect + ` AND r.id>? ORDER BY r.id LIMIT ?`

func scanReport(row interface{ Scan(...any) error }) (d credits.ReportedData, reporter int64, err error) {
	var id sql.NullInt64
	var kind, size string
	var amount, other, at int64
	if err := row.Scan(&id, &d.Entry, &kind, &d.Reason, &d.Model, &size, &amount, &reporter, &other, &d.Node, &d.Earn, &at); err != nil {
		return d, 0, err
	}
	d.Report, d.SizeClass, d.Amount, d.At = id.Int64, credits.SizeClass(size), credits.Micro(amount), time.UnixMilli(at).UTC()
	d.Side, d.Buyer, d.Seller = credits.SideBuyer, reporter, other
	if kind == credits.KindEarn {
		d.Side, d.Buyer, d.Seller = credits.SideSeller, other, reporter
	}
	return d, reporter, nil
}

// ReportUse records that owner reports the use of its own entry, and credits.reported. The bool is true when it was
// reported before: the first report stays. sql.ErrNoRows when the entry is not owner's, is no use between two accounts,
// or its other account is forgotten; ErrCreditInput for a reason the side does not have.
func (s *Store) ReportUse(owner, entry int64, reason string, now time.Time) (credits.ReportedData, bool, error) {
	return s.reportUse(reason, now, ` AND e.owner_id=? AND e.id=?`, owner, entry)
}

// ReportRequest is ReportUse for the request with the X-Request-ID request that owner's client key made.
func (s *Store) ReportRequest(owner, key int64, request, reason string, now time.Time) (credits.ReportedData, bool, error) {
	return s.reportUse(reason, now, ` AND e.owner_id=? AND e.ref=(SELECT 'settle:'||ref||':spend' FROM holds WHERE base_ref=? AND state='captured')`,
		owner, "r:"+strconv.FormatInt(key, 10)+":"+request)
}

func (s *Store) reportUse(reason string, now time.Time, where string, args ...any) (d credits.ReportedData, dup bool, err error) {
	err = s.ledgerTx(func(tx *sql.Tx) error {
		var owner int64
		var err error
		if d, owner, err = scanReport(tx.QueryRow(reportSelect+where, args...)); err != nil {
			return err
		}
		if dup = d.Report != 0; dup {
			return nil
		}
		if credits.ReportText(d.Side, reason) == "" {
			var codes []string
			for _, r := range credits.ReportReasons[d.Side] {
				codes = append(codes, r.Code)
			}
			return inputErr("reason: one of " + strings.Join(codes, ", "))
		}
		var today int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM credit_reports WHERE owner_id=? AND created_at>=?`, owner,
			now.UTC().Truncate(24*time.Hour).UnixMilli()).Scan(&today); err != nil {
			return err
		}
		if today >= credits.ReportsPerDay {
			return ErrReportLimit
		}
		res, err := tx.Exec(`INSERT INTO credit_reports(entry_id,owner_id,reason,created_at) VALUES(?,?,?,?)`, d.Entry, owner, reason, now.UnixMilli())
		if err != nil {
			return err
		}
		d.Report, _ = res.LastInsertId()
		d.Reason, d.At = reason, time.UnixMilli(now.UnixMilli()).UTC()
		_, err = addCreditEvent(tx, credits.EventReported, strconv.FormatInt(d.Entry, 10), owner, now, d)
		return err
	})
	return d, dup, err
}

// CreditReports is the operator's list of reports with ids above after, oldest first; limit 1..1000.
func (s *Store) CreditReports(after int64, limit int) ([]credits.ReportedData, error) {
	rows, err := s.db.Query(reportList, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []credits.ReportedData{}
	for rows.Next() {
		d, _, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ReportedBy are the reasons of owner's reports of its entries from..to, by entry.
func (s *Store) ReportedBy(owner, from, to int64) (map[int64]string, error) {
	rows, err := s.db.Query(`SELECT entry_id, reason FROM credit_reports WHERE owner_id=? AND entry_id BETWEEN ? AND ?`, owner, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var entry int64
		var reason string
		if err := rows.Scan(&entry, &reason); err != nil {
			return nil, err
		}
		out[entry] = reason
	}
	return out, rows.Err()
}
