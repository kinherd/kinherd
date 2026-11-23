// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"kinherd.dev/hub/server/internal/credits"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics are the hub's Prometheus counters, rendered by hand in text format 0.0.4 (the phone hub's metric names
// where they mean the same thing).
type Metrics struct {
	mu        sync.Mutex
	requests  map[string]map[int]int64 // model → status → n
	durations map[string]*histogram
	fwd       map[[2]string]map[string]int64 // node,model → status → n
	fwdSec    map[[2]string]float64
	direct    map[[2]string]map[string]int64 // node,model → status → n (served directly, reported by the node)
	directSec map[[2]string]float64
	tickets   map[string]int64    // model → tickets issued
	charged   map[string]int64    // model → micro-credits charged (marketplace)
	unverif   map[[2]string]int64 // node,model → paid direct uses reported without a valid receipt
	released  map[string]int64    // reason → priced requests served but released at settlement (not charged)
	budget    budgetMetrics       // budgets, token usage and alerts (budget_metrics.go)
}

var buckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type histogram struct {
	counts []int64
	sum    float64
	count  int64
}

// NewMetrics returns empty metrics.
func NewMetrics() *Metrics {
	return &Metrics{requests: map[string]map[int]int64{}, durations: map[string]*histogram{}, fwd: map[[2]string]map[string]int64{},
		fwdSec: map[[2]string]float64{}, direct: map[[2]string]map[string]int64{}, directSec: map[[2]string]float64{}, tickets: map[string]int64{},
		charged: map[string]int64{}, unverif: map[[2]string]int64{}, released: map[string]int64{}}
}

// Request counts one request (model "" for non-model endpoints).
func (m *Metrics) Request(model string, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.requests[model] == nil {
		m.requests[model] = map[int]int64{}
	}
	m.requests[model][status]++
}

// Duration records one successful inference.
func (m *Metrics) Duration(model string, sec float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.durations[model]
	if h == nil {
		h = &histogram{counts: make([]int64, len(buckets))}
		m.durations[model] = h
	}
	for i, b := range buckets {
		if sec <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += sec
	h.count++
}

// Forwarded records one attempt on a node (status 0 = transport failure).
func (m *Metrics) Forwarded(node, model string, status int, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{node, model}
	if m.fwd[k] == nil {
		m.fwd[k] = map[string]int64{}
	}
	st := "error"
	if status > 0 {
		st = strconv.Itoa(status)
	}
	m.fwd[k][st]++
	m.fwdSec[k] += d.Seconds()
}

// Direct records one request a node served directly for a ticket.
func (m *Metrics) Direct(node, model string, status int, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{node, model}
	if m.direct[k] == nil {
		m.direct[k] = map[string]int64{}
	}
	m.direct[k][strconv.Itoa(status)]++
	m.directSec[k] += d.Seconds()
}

// Tickets counts tickets issued for model.
func (m *Metrics) Tickets(model string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tickets[model] += int64(n)
}

// Unverified counts a paid direct use reported without a valid buyer receipt.
func (m *Metrics) Unverified(node, model string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unverif[[2]string{node, model}]++
}

// Charged counts credits charged for model (relay and direct).
func (m *Metrics) Charged(model string, c credits.Micro) {
	if c <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.charged[model] += int64(c)
}

// Released counts a served priced request released at settlement for reason (same_network, earn_cap, frozen):
// the device worked and nobody paid, which operators review (the credits.released events carry the detail).
func (m *Metrics) Released(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.released[reason]++
}

func esc(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func num(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func header(b *strings.Builder, name, typ, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func (s *Server) writeMetrics(w http.ResponseWriter) {
	m := s.metrics
	var b strings.Builder
	m.mu.Lock()
	header(&b, "aigateway_requests_total", "counter", "HTTP requests by model and status code.")
	for _, model := range sortedKeys(m.requests) {
		sts := make([]int, 0)
		for st := range m.requests[model] {
			sts = append(sts, st)
		}
		sort.Ints(sts)
		for _, st := range sts {
			fmt.Fprintf(&b, "aigateway_requests_total{model=\"%s\",status=\"%d\"} %d\n", esc(model), st, m.requests[model][st])
		}
	}
	header(&b, "aigateway_request_duration_seconds", "histogram", "Inference request duration as seen by the hub (routing + node).")
	for _, model := range sortedKeys(m.durations) {
		h := m.durations[model]
		lbl := fmt.Sprintf("model=\"%s\"", esc(model))
		var cum int64
		for i, bk := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(&b, "aigateway_request_duration_seconds_bucket{%s,le=\"%s\"} %d\n", lbl, num(bk), cum)
		}
		fmt.Fprintf(&b, "aigateway_request_duration_seconds_bucket{%s,le=\"+Inf\"} %d\n", lbl, h.count)
		fmt.Fprintf(&b, "aigateway_request_duration_seconds_sum{%s} %s\n", lbl, num(h.sum))
		fmt.Fprintf(&b, "aigateway_request_duration_seconds_count{%s} %d\n", lbl, h.count)
	}
	keys := make([][2]string, 0, len(m.fwd))
	for k := range m.fwd {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"\x00"+keys[i][1] < keys[j][0]+"\x00"+keys[j][1] })
	header(&b, "aigateway_forwarded_requests_total", "counter", "Requests sent to model nodes by node, model and status (error = transport failure).")
	for _, k := range keys {
		for _, st := range sortedKeys(m.fwd[k]) {
			fmt.Fprintf(&b, "aigateway_forwarded_requests_total{peer=\"%s\",model=\"%s\",status=\"%s\"} %d\n", esc(k[0]), esc(k[1]), st, m.fwd[k][st])
		}
	}
	header(&b, "aigateway_forwarded_seconds_total", "counter", "Wall time spent on node requests by node and model.")
	for _, k := range keys {
		fmt.Fprintf(&b, "aigateway_forwarded_seconds_total{peer=\"%s\",model=\"%s\"} %s\n", esc(k[0]), esc(k[1]), num(m.fwdSec[k]))
	}
	dkeys := make([][2]string, 0, len(m.direct))
	for k := range m.direct {
		dkeys = append(dkeys, k)
	}
	sort.Slice(dkeys, func(i, j int) bool { return dkeys[i][0]+"\x00"+dkeys[i][1] < dkeys[j][0]+"\x00"+dkeys[j][1] })
	header(&b, "aigateway_direct_requests_total", "counter", "Requests nodes served directly for tickets, by node, model and status (as reported by the node).")
	for _, k := range dkeys {
		for _, st := range sortedKeys(m.direct[k]) {
			fmt.Fprintf(&b, "aigateway_direct_requests_total{node=\"%s\",model=\"%s\",status=\"%s\"} %d\n", esc(k[0]), esc(k[1]), st, m.direct[k][st])
		}
	}
	header(&b, "aigateway_direct_seconds_total", "counter", "Handling time nodes reported for direct requests, by node and model.")
	for _, k := range dkeys {
		fmt.Fprintf(&b, "aigateway_direct_seconds_total{node=\"%s\",model=\"%s\"} %s\n", esc(k[0]), esc(k[1]), num(m.directSec[k]))
	}
	header(&b, "aigateway_tickets_issued_total", "counter", "Direct-connection tickets issued by POST /v1/route, by model.")
	for _, model := range sortedKeys(m.tickets) {
		fmt.Fprintf(&b, "aigateway_tickets_issued_total{model=\"%s\"} %d\n", esc(model), m.tickets[model])
	}
	header(&b, "aigateway_direct_unverified_total", "counter", "Paid direct uses reported without a valid buyer receipt (not charged).")
	ukeys := make([][2]string, 0, len(m.unverif))
	for k := range m.unverif {
		ukeys = append(ukeys, k)
	}
	sort.Slice(ukeys, func(i, j int) bool { return ukeys[i][0]+"\x00"+ukeys[i][1] < ukeys[j][0]+"\x00"+ukeys[j][1] })
	for _, k := range ukeys {
		fmt.Fprintf(&b, "aigateway_direct_unverified_total{node=\"%s\",model=\"%s\"} %d\n", esc(k[0]), esc(k[1]), m.unverif[k])
	}
	header(&b, "aigateway_credits_charged_total", "counter", "Marketplace credits charged to buyers, by model.")
	for _, model := range sortedKeys(m.charged) {
		fmt.Fprintf(&b, "aigateway_credits_charged_total{model=\"%s\"} %s\n", esc(model), credits.Micro(m.charged[model]))
	}
	header(&b, "aigateway_credits_served_released_total", "counter", "Priced requests served by a device but released at settlement, by reason.")
	for _, reason := range sortedKeys(m.released) {
		fmt.Fprintf(&b, "aigateway_credits_served_released_total{reason=\"%s\"} %d\n", esc(reason), m.released[reason])
	}
	m.mu.Unlock()

	snap := s.nodes.Snapshot()
	online := 0
	header(&b, "aigateway_node_up", "gauge", "1 if the node is connected and fresh.")
	for _, n := range snap {
		up := 0
		if n.Online {
			up = 1
			online++
		}
		fmt.Fprintf(&b, "aigateway_node_up{node=\"%s\",source=\"%s\"} %d\n", esc(n.Name), n.Source, up)
	}
	header(&b, "aigateway_node_inflight", "gauge", "Requests in flight per node.")
	for _, n := range snap {
		fmt.Fprintf(&b, "aigateway_node_inflight{node=\"%s\"} %d\n", esc(n.Name), n.InFlight)
	}
	header(&b, "aigateway_node_queue_depth", "gauge", "Queue depth the node reported in its last heartbeat.")
	for _, n := range snap {
		fmt.Fprintf(&b, "aigateway_node_queue_depth{node=\"%s\"} %d\n", esc(n.Name), n.Queue)
	}
	header(&b, "aigateway_node_latency_ms", "gauge", "EWMA round-trip latency per node and model.")
	for _, n := range snap {
		for _, model := range sortedKeys(n.LatencyMS) {
			fmt.Fprintf(&b, "aigateway_node_latency_ms{node=\"%s\",model=\"%s\"} %s\n", esc(n.Name), esc(model), num(math.Round(n.LatencyMS[model]*10)/10))
		}
	}
	header(&b, "aigateway_nodes_online", "gauge", "Number of online nodes.")
	fmt.Fprintf(&b, "aigateway_nodes_online %d\n", online)
	header(&b, "aigateway_models_available", "gauge", "Distinct models offered by online nodes.")
	fmt.Fprintf(&b, "aigateway_models_available %d\n", len(s.nodes.Catalog()))
	header(&b, "aigateway_audit_dropped_total", "counter", "Audit entries dropped because the writer queue was full.")
	fmt.Fprintf(&b, "aigateway_audit_dropped_total %d\n", s.st.Dropped())
	m.budget.write(&b)
	header(&b, "aigateway_build_info", "gauge", "Build version and commit.")
	fmt.Fprintf(&b, "aigateway_build_info{version=\"%s\",commit=\"%s\"} 1\n", esc(s.build.Version), esc(s.build.Commit))
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
