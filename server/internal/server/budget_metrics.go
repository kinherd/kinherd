// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"kinherd.dev/hub/server/internal/protocol"
)

// budgetMetrics are the Prometheus counters of budgets, token usage and budget alerts.
type budgetMetrics struct {
	mu       sync.Mutex
	alerts   map[[2]string]int64 // scope, threshold → alerts fired
	webhooks map[string]int64    // ok | failed | dropped → webhook deliveries
	denied   map[string]int64    // key | team | reserve → requests refused with budget_exceeded
	tokens   map[[2]string]int64 // node, in|out → tokens counted
	estimate map[[2]string]int64 // node, in|out → those of tokens that are the hub's estimate
}

func incr[K comparable](m *map[K]int64, k K, n int64) {
	if *m == nil {
		*m = map[K]int64{}
	}
	(*m)[k] += n
}

// AlertFired counts one budget alert.
func (m *Metrics) AlertFired(scope string, threshold int) {
	m.budget.mu.Lock()
	defer m.budget.mu.Unlock()
	incr(&m.budget.alerts, [2]string{scope, fmt.Sprint(threshold)}, 1)
}

// Webhook counts one alert webhook delivery outcome.
func (m *Metrics) Webhook(result string) {
	m.budget.mu.Lock()
	defer m.budget.mu.Unlock()
	incr(&m.budget.webhooks, result, 1)
}

// BudgetDenied counts one request refused because of a budget.
func (m *Metrics) BudgetDenied(scope string) {
	m.budget.mu.Lock()
	defer m.budget.mu.Unlock()
	incr(&m.budget.denied, scope, 1)
}

// Tokens counts a run's tokens: what the node reported, or the hub's estimate.
func (m *Metrics) Tokens(node string, u *protocol.Usage, estimated bool) {
	if u == nil {
		return
	}
	m.budget.mu.Lock()
	defer m.budget.mu.Unlock()
	incr(&m.budget.tokens, [2]string{node, "input"}, u.InputTokens)
	incr(&m.budget.tokens, [2]string{node, "output"}, u.OutputTokens)
	if estimated {
		incr(&m.budget.estimate, [2]string{node, "input"}, u.InputTokens)
		incr(&m.budget.estimate, [2]string{node, "output"}, u.OutputTokens)
	}
}

func sortedPairs(m map[[2]string]int64) [][2]string {
	ks := make([][2]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i][0]+"\x00"+ks[i][1] < ks[j][0]+"\x00"+ks[j][1] })
	return ks
}

func (bm *budgetMetrics) write(b *strings.Builder) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	header(b, "aigateway_budget_alerts_total", "counter", "Budget alerts fired, by scope (key, team) and threshold percent.")
	for _, k := range sortedPairs(bm.alerts) {
		fmt.Fprintf(b, "aigateway_budget_alerts_total{scope=\"%s\",threshold=\"%s\"} %d\n", k[0], k[1], bm.alerts[k])
	}
	header(b, "aigateway_budget_alert_webhooks_total", "counter", "Budget alert webhook deliveries, by result (ok, failed, dropped).")
	for _, k := range sortedKeys(bm.webhooks) {
		fmt.Fprintf(b, "aigateway_budget_alert_webhooks_total{result=\"%s\"} %d\n", k, bm.webhooks[k])
	}
	header(b, "aigateway_budget_denied_total", "counter", "Requests refused with budget_exceeded, by the cap that refused them.")
	for _, k := range sortedKeys(bm.denied) {
		fmt.Fprintf(b, "aigateway_budget_denied_total{scope=\"%s\"} %d\n", k, bm.denied[k])
	}
	header(b, "aigateway_tokens_total", "counter", "Tokens of runs and direct usage as nodes and providers reported them or the hub estimated them, by node and kind (input, output).")
	for _, k := range sortedPairs(bm.tokens) {
		fmt.Fprintf(b, "aigateway_tokens_total{node=\"%s\",kind=\"%s\"} %d\n", esc(k[0]), k[1], bm.tokens[k])
	}
	header(b, "aigateway_tokens_estimated_total", "counter", "The part of aigateway_tokens_total that is the hub's estimate (no report, or a run that ended midway).")
	for _, k := range sortedPairs(bm.estimate) {
		fmt.Fprintf(b, "aigateway_tokens_estimated_total{node=\"%s\",kind=\"%s\"} %d\n", esc(k[0]), k[1], bm.estimate[k])
	}
}
