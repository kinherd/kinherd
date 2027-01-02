// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Entry is one audited request. It never holds secrets or request bodies.
type Entry struct {
	Time      time.Time `json:"time"`
	Key       string    `json:"key"`
	IP        string    `json:"ip"`
	Method    string    `json:"method"`
	Endpoint  string    `json:"endpoint"`
	Model     string    `json:"model,omitempty"`
	Node      string    `json:"node,omitempty"`
	Status    int       `json:"status"`
	MS        int64     `json:"ms"`
	BytesIn   int64     `json:"bytesIn"`
	BytesOut  int64     `json:"bytesOut"`
	RequestID string    `json:"requestId,omitempty"`
	// Source is "" for requests the hub handled (relay), SourceTicket for a /v1/route call that issued tickets,
	// SourceDirect for a request a node served directly and reported (docs/DIRECT.md).
	Source string `json:"source,omitempty"`
	// Tickets is the number of tickets a SourceTicket route call issued (usage counter only; not stored in the
	// audit row). The route call itself is one request; each reported direct use is one more.
	Tickets int `json:"tickets,omitempty"`
	// Path is how the request was served (protocol.Path*: hub-lan, hub-public, direct-lan, cloud-provider, …);
	// "" when it ran nowhere (refused, failed before a node, not an inference).
	Path string `json:"path,omitempty"`
	// Owner is the account of the authenticated key (0 = none or unknown; never inferred from the key's name).
	Owner int64 `json:"owner,omitempty"`
}

// Local reports whether the entry was served on a local path (for the dashboard).
func (e Entry) Local() bool { return e.Path == "ipc" || e.Path == "direct-lan" || e.Path == "hub-lan" }

// Audit sources.
const (
	SourceTicket = "ticket"
	SourceDirect = "direct"
	// SourceUnverified is a direct use a node reported for a priced ticket without a valid buyer receipt: audited,
	// never charged, and not counted in the buyer's usage or quota.
	SourceUnverified = "direct-unverified"
	// SourceBudgetAlert is a budget alert that fired (docs/SERVER.md, "Budgets, teams and alerts"): audited, not a
	// request, so it never counts in usage or quotas.
	SourceBudgetAlert = "budget-alert"
	// sourceRefused is no request and gets no audit row: it takes the request a limit refused, which has its own entry,
	// out of the day's quota (RecordRefused).
	sourceRefused = "refused"
)

type writer struct {
	db      *sql.DB
	ch      chan any
	done    chan struct{}
	jsonl   *os.File
	dropped atomic.Int64
	closed  atomic.Bool
	// mu orders sends on ch (read lock) against closing it (write lock): a request that finishes after shutdown
	// (a hijacked WebSocket) must not send on the closed channel.
	mu sync.RWMutex

	// The rest belongs to loop: entries taken from ch and not stored yet, whether the last try failed, and how many
	// tries failed although the database gave the write lock.
	batch   []Entry
	failing bool
	fails   int
}

const (
	auditBatch = 512  // entries in one transaction
	auditKeep  = 8192 // entries kept while the database takes none; beyond that the oldest are dropped
	auditEvery = 250 * time.Millisecond
	auditTries = 3  // failed tries of a batch before its entries are written one by one
	auditBad   = 16 // entries in a row that fail alone before the pass is given up: then it is not the entries
)

var errNoWrite = errors.New("no write transaction")

type flushReq chan struct{}

func newWriter(db *sql.DB, jsonlPath string) (*writer, error) {
	if err := addRefused(db); err != nil {
		return nil, fmt.Errorf("usage_daily.refused: %w", err)
	}
	w := &writer{db: db, ch: make(chan any, 8192), done: make(chan struct{})}
	if jsonlPath != "" {
		f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("audit jsonl: %w", err)
		}
		w.jsonl = f
	}
	go w.loop()
	return w, nil
}

// addRefused adds usage_daily.refused: how many of requests a limit refused. It is not in addedColumns because
// usageOwnerKey runs after that list and rebuilds the table of an old hub with the columns it knows. An older hub
// ignores the column and counts refused requests again.
func addRefused(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('usage_daily') WHERE name='refused'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.Exec(`ALTER TABLE usage_daily ADD COLUMN refused INTEGER NOT NULL DEFAULT 0`)
	return err
}

// RecordRefused notes that a limit refused a request key made at t, so that RequestsOnDay and OwnerRequestsOnDay leave
// it out. The request is recorded like every other (Record): the usage people see has it.
func (s *Store) RecordRefused(key string, owner int64, t time.Time) {
	s.Record(Entry{Time: t, Key: key, Owner: owner, Source: sourceRefused})
}

// Record queues an audit entry (and its usage aggregate). It never blocks: when the queue is full the entry is
// dropped and counted (see Dropped).
func (s *Store) Record(e Entry) {
	s.w.mu.RLock()
	defer s.w.mu.RUnlock()
	if s.w.closed.Load() {
		return
	}
	select {
	case s.w.ch <- e:
	default:
		s.w.dropped.Add(1)
	}
}

// Dropped is the number of audit entries lost: to a full queue, to an error of their own, or because the database
// took none until the hub stopped.
func (s *Store) Dropped() int64 { return s.w.dropped.Load() }

func (w *writer) flush() {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed.Load() {
		return
	}
	r := make(flushReq)
	w.ch <- r
	<-r
}

func (w *writer) close() {
	w.mu.Lock()
	if w.closed.Swap(true) {
		w.mu.Unlock()
		return
	}
	close(w.ch)
	w.mu.Unlock()
	<-w.done
	if w.jsonl != nil {
		w.jsonl.Close()
	}
}

func (w *writer) loop() {
	defer close(w.done)
	tick := time.NewTicker(auditEvery)
	defer tick.Stop()
	for {
		select {
		case m, ok := <-w.ch:
			if !ok {
				w.finish()
				return
			}
			switch v := m.(type) {
			case Entry:
				w.take(v)
				if len(w.batch) < auditBatch || w.failing {
					continue
				}
				w.store()
			case flushReq:
				w.store()
				close(v)
			}
		case <-tick.C:
			w.store()
		}
		tick.Reset(auditEvery) // a try may have waited seconds for the write lock: empty the queue before the next
	}
}

// take adds an entry to those waiting for the database, and to the JSONL file.
func (w *writer) take(e Entry) {
	if w.jsonl != nil && e.Source != sourceRefused {
		b, _ := json.Marshal(e)
		_, _ = w.jsonl.Write(append(b, '\n'))
	}
	if len(w.batch) >= auditKeep {
		w.batch = w.batch[1:]
		w.dropped.Add(1)
	}
	w.batch = append(w.batch, e)
}

// store writes the waiting entries. What the database does not take stays for the next try.
func (w *writer) store() {
	for len(w.batch) > 0 {
		n := min(len(w.batch), auditBatch)
		err := w.write(w.batch[:n])
		if err != nil {
			if !w.failing {
				slog.Error("audit: not stored, trying again", "err", err)
			}
			w.failing = true
			if errors.Is(err, errNoWrite) {
				return
			}
			if w.fails++; w.fails >= auditTries {
				w.storeEach(n)
			}
			return
		}
		w.batch = w.batch[n:]
		if w.failing {
			slog.Info("audit: stored again")
		}
		w.failing, w.fails = false, 0
	}
}

// storeEach writes the first n waiting entries one by one. An entry that fails is dropped once a later one is
// stored; until then the fault may be the database's, and it waits behind the others.
func (w *writer) storeEach(n int) {
	var bad []Entry
	i := 0
	for i < n && len(bad) < auditBad {
		err := w.write(w.batch[i : i+1])
		if errors.Is(err, errNoWrite) {
			break
		}
		if err != nil {
			bad = append(bad, w.batch[i])
		} else if len(bad) > 0 {
			slog.Error("audit: entries dropped, the database refuses them", "entries", len(bad))
			w.dropped.Add(int64(len(bad)))
			bad = nil
		}
		i++
	}
	w.batch = append(w.batch[i:], bad...)
}

// finish stores what is left when the hub stops; what the database does not take now is lost, and counted.
func (w *writer) finish() {
	w.fails = auditTries
	for before := len(w.batch) + 1; len(w.batch) > 0 && len(w.batch) < before; {
		before = len(w.batch)
		w.store()
	}
	if n := len(w.batch); n > 0 {
		w.dropped.Add(int64(n))
		slog.Error("audit: entries lost, the database took none before the hub stopped", "entries", n)
	}
}

// Day is the UTC calendar day used for usage and quotas.
func Day(t time.Time) string { return t.UTC().Format("2006-01-02") }

// write stores batch in one transaction, all of it or nothing.
func (w *writer) write(batch []Entry) error {
	tx, err := w.db.Begin()
	if err != nil {
		return fmt.Errorf("%w: %w", errNoWrite, err)
	}
	defer tx.Rollback() //nolint:errcheck
	ins, err := tx.Prepare(`INSERT INTO audit(ts,key_name,ip,method,endpoint,model,node,status,ms,bytes_in,bytes_out,request_id,source,path,owner_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	// Every relayed request, route call and reported direct use adds one to requests, which daily quotas count
	// (so the count survives a restart) without those a limit refused (refused); routes, tickets and direct split them
	// for the usage page.
	// owner_id is part of the conflict key: each owner's usage is its own row, and the owner always comes from
	// the entry (the authenticated key), never from the key's name.
	up, err := tx.Prepare(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total,tickets,routes,owner_id,bytes_out) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(day,key_name,model,owner_id) DO UPDATE SET requests=requests+excluded.requests, errors=errors+excluded.errors,
		bytes_in=bytes_in+excluded.bytes_in, ms_total=ms_total+excluded.ms_total, tickets=tickets+excluded.tickets, routes=routes+excluded.routes,
		bytes_out=bytes_out+excluded.bytes_out`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	upDirect, err := tx.Prepare(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total,direct,direct_errors,direct_bytes_in,direct_ms_total,owner_id,direct_bytes_out)
		VALUES(?,?,?,1,0,0,0,1,?,?,?,?,?)
		ON CONFLICT(day,key_name,model,owner_id) DO UPDATE SET requests=requests+1, direct=direct+1, direct_errors=direct_errors+excluded.direct_errors,
		direct_bytes_in=direct_bytes_in+excluded.direct_bytes_in, direct_ms_total=direct_ms_total+excluded.direct_ms_total,
		direct_bytes_out=direct_bytes_out+excluded.direct_bytes_out`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	last := map[string]int64{}
	for _, e := range batch {
		owner := max(e.Owner, 0)
		if e.Source == sourceRefused { // refused before its model was read: the same row as the request itself
			if _, err := tx.Exec(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total,owner_id,refused) VALUES(?,?,'',0,0,0,0,?,1)
				ON CONFLICT(day,key_name,model,owner_id) DO UPDATE SET refused=refused+1`, Day(e.Time), e.Key, owner); err != nil {
				return fmt.Errorf("usage: %w", err)
			}
			continue
		}
		var ownerCol any
		if owner > 0 {
			ownerCol = owner
		}
		if _, err := ins.Exec(e.Time.UnixMilli(), nullStr(e.Key), e.IP, e.Method, e.Endpoint, nullStr(e.Model), nullStr(e.Node),
			e.Status, e.MS, e.BytesIn, e.BytesOut, nullStr(e.RequestID), nullStr(e.Source), nullStr(e.Path), ownerCol); err != nil {
			return fmt.Errorf("insert: %w", err)
		}
		if e.Key == "" || e.Source == SourceUnverified || e.Source == SourceBudgetAlert {
			continue
		}
		errs := 0
		if e.Status >= 400 {
			errs = 1
		}
		var err error
		switch e.Source {
		case SourceDirect:
			_, err = upDirect.Exec(Day(e.Time), e.Key, e.Model, errs, e.BytesIn, e.MS, owner, e.BytesOut)
		case SourceTicket:
			_, err = up.Exec(Day(e.Time), e.Key, e.Model, 1, errs, e.BytesIn, e.MS, e.Tickets, 1, owner, e.BytesOut)
		default:
			_, err = up.Exec(Day(e.Time), e.Key, e.Model, 1, errs, e.BytesIn, e.MS, 0, 0, owner, e.BytesOut)
		}
		if err != nil {
			return fmt.Errorf("usage: %w", err)
		}
		if e.Time.UnixMilli() > last[e.Key] {
			last[e.Key] = e.Time.UnixMilli()
		}
	}
	for name, ts := range last {
		_, _ = tx.Exec(`UPDATE keys SET last_used_at=? WHERE name=? AND revoked_at IS NULL AND (last_used_at IS NULL OR last_used_at<?)`, ts, name, ts)
	}
	return tx.Commit()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// AuditPage returns entries newest first, with the total count, optionally filtered by key and model.
func (s *Store) AuditPage(limit, offset int, key, model string) ([]Entry, int, error) {
	where, args := "WHERE 1=1", []any{}
	if key != "" {
		where += " AND key_name=?"
		args = append(args, key)
	}
	if model != "" {
		where += " AND model=?"
		args = append(args, model)
	}
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT ts,COALESCE(key_name,''),ip,method,endpoint,COALESCE(model,''),COALESCE(node,''),status,ms,bytes_in,bytes_out,COALESCE(request_id,''),COALESCE(source,''),COALESCE(path,''),COALESCE(owner_id,0)
		FROM audit `+where+` ORDER BY id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		var ts int64
		if err := rows.Scan(&ts, &e.Key, &e.IP, &e.Method, &e.Endpoint, &e.Model, &e.Node, &e.Status, &e.MS, &e.BytesIn, &e.BytesOut, &e.RequestID, &e.Source, &e.Path, &e.Owner); err != nil {
			return nil, 0, err
		}
		e.Time = time.UnixMilli(ts).UTC()
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// Usage is one day × key × model aggregate.
type Usage struct {
	Day      string `json:"day"`
	Key      string `json:"key"`
	Owner    int64  `json:"owner"`
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	Errors   int64  `json:"errors"`
	// BytesIn and BytesOut are the request and response bodies the hub received and sent for these requests.
	BytesIn  int64 `json:"bytesIn"`
	BytesOut int64 `json:"bytesOut"`
	AvgMS    int64 `json:"avgMs"`
	// Requests counts relayed requests, route calls (Routes) and reported direct uses (Direct). Tickets: direct
	// tickets issued by those route calls. Direct*: requests nodes served directly.
	Routes        int64 `json:"routes"`
	Tickets       int64 `json:"tickets"`
	Direct        int64 `json:"direct"`
	DirectErrors  int64 `json:"directErrors"`
	DirectBytesIn int64 `json:"directBytesIn"`
	// DirectBytesOut: response bytes nodes reported for direct uses (0 when a node does not report them).
	DirectBytesOut int64 `json:"directBytesOut"`
	DirectAvgMS    int64 `json:"directAvgMs"`
}

// AllOwners selects the usage of every owner (UsageOf, OwnerUsageSince).
const AllOwners int64 = -1

// The most rows UsageOf and OwnerUsageSince return: the newest ones.
const (
	MaxUsageRows      = 5000
	MaxOwnerUsageRows = 10000
)

// UsageOf returns owner's aggregates (AllOwners: everyone's) from day (YYYY-MM-DD) on, newest day first.
func (s *Store) UsageOf(day string, owner int64) ([]Usage, error) {
	where, args := `day>=?`, []any{day}
	if owner != AllOwners {
		where += ` AND owner_id=?`
		args = append(args, owner)
	}
	rows, err := s.db.Query(`SELECT day,key_name,owner_id,model,requests,errors,bytes_in,bytes_out,ms_total,routes,tickets,direct,direct_errors,direct_bytes_in,direct_bytes_out,direct_ms_total
		FROM usage_daily WHERE `+where+` ORDER BY day DESC, requests+direct DESC LIMIT ?`, append(args, MaxUsageRows)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Usage{}
	for rows.Next() {
		var u Usage
		var msTotal, directMS int64
		if err := rows.Scan(&u.Day, &u.Key, &u.Owner, &u.Model, &u.Requests, &u.Errors, &u.BytesIn, &u.BytesOut, &msTotal, &u.Routes, &u.Tickets, &u.Direct,
			&u.DirectErrors, &u.DirectBytesIn, &u.DirectBytesOut, &directMS); err != nil {
			return nil, err
		}
		if n := u.Requests - u.Direct; n > 0 {
			u.AvgMS = msTotal / n
		}
		if u.Direct > 0 {
			u.DirectAvgMS = directMS / u.Direct
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// OwnerUsage is one owner's usage on one UTC day, over all its keys and models (revoked keys included).
type OwnerUsage struct {
	Day   string `json:"day"`
	Owner int64  `json:"owner"`
	// Requests counts relayed requests, route calls (Routes) and reported direct uses (Direct), as in Usage.
	Requests int64 `json:"requests"`
	Errors   int64 `json:"errors"`
	Routes   int64 `json:"routes"`
	Tickets  int64 `json:"tickets"`
	// BytesIn and BytesOut: request and response bodies through the hub.
	BytesIn  int64 `json:"bytesIn"`
	BytesOut int64 `json:"bytesOut"`
	// Direct*: uses nodes served directly and reported.
	Direct         int64 `json:"direct"`
	DirectErrors   int64 `json:"directErrors"`
	DirectBytesIn  int64 `json:"directBytesIn"`
	DirectBytesOut int64 `json:"directBytesOut"`
}

// Relayed is the number of requests the hub relayed to a node or provider (neither route calls nor direct uses).
func (u OwnerUsage) Relayed() int64 { return u.Requests - u.Routes - u.Direct }

// OwnerUsageSince returns per-owner daily totals from day on (through until, when not ""), newest day first;
// owner AllOwners selects everyone. Rows of requests without an owner (owner 0) are left out.
func (s *Store) OwnerUsageSince(day, until string, owner int64) ([]OwnerUsage, error) {
	where, args := `day>=? AND owner_id>0`, []any{day}
	if until != "" {
		where += ` AND day<=?`
		args = append(args, until)
	}
	if owner != AllOwners {
		where += ` AND owner_id=?`
		args = append(args, owner)
	}
	rows, err := s.db.Query(`SELECT day,owner_id,SUM(requests),SUM(errors),SUM(routes),SUM(tickets),SUM(bytes_in),SUM(bytes_out),
		SUM(direct),SUM(direct_errors),SUM(direct_bytes_in),SUM(direct_bytes_out)
		FROM usage_daily WHERE `+where+` GROUP BY day, owner_id ORDER BY day DESC, owner_id LIMIT ?`, append(args, MaxOwnerUsageRows)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OwnerUsage{}
	for rows.Next() {
		var u OwnerUsage
		if err := rows.Scan(&u.Day, &u.Owner, &u.Requests, &u.Errors, &u.Routes, &u.Tickets, &u.BytesIn, &u.BytesOut,
			&u.Direct, &u.DirectErrors, &u.DirectBytesIn, &u.DirectBytesOut); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// RequestsOnDay is the number of requests a key made on a UTC day, for daily quotas: without those a limit refused.
func (s *Store) RequestsOnDay(key, day string) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT SUM(MAX(requests-refused,0)) FROM usage_daily WHERE key_name=? AND day=?`, key, day).Scan(&n)
	return n.Int64, err
}

// OwnerRequestsOnDay is RequestsOnDay for all of owner's client keys together (revoked ones included).
func (s *Store) OwnerRequestsOnDay(owner int64, day string) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT SUM(MAX(u.requests-u.refused,0)) FROM usage_daily u WHERE u.day=?1 AND u.owner_id=?2 AND u.key_name IN (SELECT name FROM keys WHERE owner_id=?2 AND kind='client')`, day, owner).Scan(&n)
	return n.Int64, err
}

// PruneAudit deletes audit rows older than days (0 = keep forever); usage aggregates are kept.
func (s *Store) PruneAudit(days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	return s.prune("audit", "ts", time.Now().AddDate(0, 0, -days).UnixMilli())
}

// pruneStep is how many rows one transaction of prune deletes.
const pruneStep = 5000

// prune deletes the rows of table whose column is below before, in steps that leave the write lock to others in
// between: one DELETE of a day's audit log would hold it for seconds. The pause is as long as the step, so that a
// writer gets in on a slow disk too: SQLite asks for the lock only every 100 ms after a while.
func (s *Store) prune(table, column string, before any) (int64, error) {
	return s.pruneBy(pruneStep, table, column, "", before)
}

// pruneBy is prune with steps of another size, for tables whose rows take longer to delete, and only for rows that meet
// and, a further condition ("" = none).
func (s *Store) pruneBy(step int64, table, column, and string, before any) (int64, error) {
	q := fmt.Sprintf(`DELETE FROM %[1]s WHERE rowid IN (SELECT rowid FROM %[1]s WHERE %[2]s<? %[4]s ORDER BY %[2]s LIMIT %[3]d)`, table, column, step, and)
	for total := int64(0); ; {
		start := time.Now()
		res, err := s.db.Exec(q, before)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		total += n
		if err != nil || n < step {
			return total, err
		}
		time.Sleep(max(10*time.Millisecond, time.Since(start)))
	}
}
