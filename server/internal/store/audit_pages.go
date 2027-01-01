// SPDX-License-Identifier: Apache-2.0

package store

import "time"

// What the operator's Overview and Usage pages read from the audit log and the daily usage.

// calls selects the requests other people, apps and nodes sent. The dashboard, the account pages and the admin API
// are left out, or looking at the numbers would change them; so are the log's rows that are no HTTP request.
const calls = `endpoint LIKE '/%' AND endpoint NOT IN ('/admin','/account') AND endpoint NOT LIKE '/admin/%'
	AND endpoint NOT LIKE '/account/%' AND endpoint NOT LIKE '/v1/admin/%'`

// CallCounts returns the calls since t and how many of them failed (status ≥ 400).
func (s *Store) CallCounts(since time.Time) (requests, errors int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(status>=400),0) FROM audit WHERE ts>=? AND `+calls, since.UnixMilli()).Scan(&requests, &errors)
	return
}

// RecentCalls returns the last n calls, newest first.
func (s *Store) RecentCalls(n int) ([]Entry, error) {
	rows, err := s.db.Query(`SELECT ts,COALESCE(key_name,''),ip,method,endpoint,COALESCE(model,''),COALESCE(node,''),status,ms,bytes_in,bytes_out,COALESCE(path,'')
		FROM audit WHERE `+calls+` ORDER BY id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var ts int64
		if err := rows.Scan(&ts, &e.Key, &e.IP, &e.Method, &e.Endpoint, &e.Model, &e.Node, &e.Status, &e.MS, &e.BytesIn, &e.BytesOut, &e.Path); err != nil {
			return nil, err
		}
		e.Time = time.UnixMilli(ts).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// ModelAnswered reports whether any model request ever succeeded (within the kept daily usage).
func (s *Store) ModelAnswered() (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM usage_daily WHERE model<>'' AND requests-routes>errors+direct_errors)`).Scan(&ok)
	return ok, err
}

// UsageTotal is one key's usage over a period, all days and models.
type UsageTotal struct {
	Key                    string
	Relay, Errors, Tickets int64
	Direct, DirectErrors   int64
}

// UsageTotals sums the usage of every key from day (YYYY-MM-DD) on, busiest key first.
func (s *Store) UsageTotals(day string) ([]UsageTotal, error) {
	rows, err := s.db.Query(`SELECT key_name,SUM(requests-routes-direct),SUM(errors),SUM(tickets),SUM(direct),SUM(direct_errors)
		FROM usage_daily WHERE day>=? GROUP BY key_name ORDER BY SUM(requests+direct) DESC, key_name`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageTotal
	for rows.Next() {
		var t UsageTotal
		if err := rows.Scan(&t.Key, &t.Relay, &t.Errors, &t.Tickets, &t.Direct, &t.DirectErrors); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UsagePage returns one page of the daily rows from day on, newest day first, and how many rows there are.
func (s *Store) UsagePage(day string, limit, offset int) ([]Usage, int, error) {
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_daily WHERE day>=?`, day).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT day,key_name,model,requests,errors,bytes_in,ms_total,tickets,direct,direct_errors,direct_bytes_in,direct_ms_total
		FROM usage_daily WHERE day>=? ORDER BY day DESC, requests+direct DESC, key_name, model, owner_id LIMIT ? OFFSET ?`, day, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var u Usage
		var ms, directMS int64
		if err := rows.Scan(&u.Day, &u.Key, &u.Model, &u.Requests, &u.Errors, &u.BytesIn, &ms, &u.Tickets, &u.Direct, &u.DirectErrors, &u.DirectBytesIn, &directMS); err != nil {
			return nil, 0, err
		}
		if n := u.Requests - u.Direct; n > 0 {
			u.AvgMS = ms / n
		}
		if u.Direct > 0 {
			u.DirectAvgMS = directMS / u.Direct
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}
