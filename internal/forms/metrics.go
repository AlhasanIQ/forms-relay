package forms

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/AlhasanIQ/forms-relay/internal/buildinfo"
)

// Results a notification can have, per destination.
const (
	resultSent      = "sent"      // a delivery succeeded
	resultRetried   = "retried"   // an attempt failed and will be made again
	resultFailed    = "failed"    // a delivery was given up on; see Store.Requeue
	resultCoalesced = "coalesced" // a chat message was folded into a burst digest
)

var allResults = []string{resultSent, resultRetried, resultFailed, resultCoalesced}

// metrics counts submission outcomes, routing and delivery results, so a spam
// wave, a check that starts rejecting real visitors, or a destination that
// has stopped accepting messages is visible in Prometheus instead of only in
// SQLite.
type metrics struct {
	mu            sync.Mutex
	submissions   map[[2]string]uint64 // {site, outcome}
	notifications map[[2]string]uint64 // {destination, result}
	routes        map[string]uint64
	unrouted      map[string]uint64 // site
	destinations  []string
}

// newMetrics publishes an explicit zero for every series it will ever count.
// Without that an alert on a rate cannot tell "no failures" from "this build
// never had the series".
func newMetrics(sites, destinations, routes []string) *metrics {
	m := &metrics{
		submissions:   make(map[[2]string]uint64),
		notifications: make(map[[2]string]uint64),
		routes:        make(map[string]uint64),
		unrouted:      make(map[string]uint64),
		destinations:  destinations,
	}
	for _, site := range sites {
		m.unrouted[site] = 0
		for _, outcome := range AllOutcomes {
			m.submissions[[2]string{site, string(outcome)}] = 0
		}
	}
	for _, dest := range destinations {
		for _, result := range allResults {
			m.notifications[[2]string{dest, result}] = 0
		}
	}
	for _, route := range routes {
		m.routes[route] = 0
	}
	return m
}

func (m *metrics) recordSubmission(site string, outcome Outcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.submissions[[2]string{site, string(outcome)}]++
}

func (m *metrics) recordNotification(destination, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifications[[2]string{destination, result}]++
}

// recordRoutes counts the routes an accepted submission matched, or the
// submission as unrouted when it matched none.
func (m *metrics) recordRoutes(site string, routes []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(routes) == 0 {
		m.unrouted[site]++
	}
	for _, route := range routes {
		m.routes[route]++
	}
}

// writeTo renders the Prometheus text exposition format. The outbox gauges
// are read from the store at scrape time, so they are true across restarts.
func (m *metrics) writeTo(w io.Writer, outbox []OutboxStat, now time.Time) {
	m.mu.Lock()
	submissions := sortedPairs(m.submissions)
	notifications := sortedPairs(m.notifications)
	routes := make([]string, 0, len(m.routes))
	for name := range m.routes {
		routes = append(routes, name)
	}
	sort.Strings(routes)
	routeCounts := make([]uint64, len(routes))
	for i, name := range routes {
		routeCounts[i] = m.routes[name]
	}
	sites := make([]string, 0, len(m.unrouted))
	for site := range m.unrouted {
		sites = append(sites, site)
	}
	sort.Strings(sites)
	unrouted := make([]uint64, len(sites))
	for i, site := range sites {
		unrouted[i] = m.unrouted[site]
	}
	m.mu.Unlock()

	// Destinations with nothing queued still report zero; ones that were
	// removed from the routing file but still hold rows are reported too.
	stats := make(map[string]OutboxStat, len(outbox))
	names := append([]string(nil), m.destinations...)
	for _, st := range outbox {
		if !slices.Contains(m.destinations, st.Destination) {
			names = append(names, st.Destination)
		}
		stats[st.Destination] = st
	}
	sort.Strings(names)

	fmt.Fprintf(w, "forms_relay_build_info{commit=%q} 1\n", buildinfo.Commit)

	header(w, "forms_relay_submissions_total", "counter", "Contact-form attempts by site and outcome.")
	for _, s := range submissions {
		fmt.Fprintf(w, "forms_relay_submissions_total{site=%q,outcome=%q} %d\n", s.key[0], s.key[1], s.n)
	}
	header(w, "forms_relay_route_matches_total", "counter", "Accepted submissions matched by each route.")
	for i, name := range routes {
		fmt.Fprintf(w, "forms_relay_route_matches_total{route=%q} %d\n", name, routeCounts[i])
	}
	header(w, "forms_relay_unrouted_total", "counter", "Accepted submissions that matched no route: stored, not delivered.")
	for i, site := range sites {
		fmt.Fprintf(w, "forms_relay_unrouted_total{site=%q} %d\n", site, unrouted[i])
	}
	header(w, "forms_relay_notifications_total", "counter", "Delivery results by destination.")
	for _, n := range notifications {
		fmt.Fprintf(w, "forms_relay_notifications_total{destination=%q,result=%q} %d\n", n.key[0], n.key[1], n.n)
	}
	header(w, "forms_relay_outbox_pending", "gauge", "Deliveries waiting to be made or retried.")
	for _, name := range names {
		fmt.Fprintf(w, "forms_relay_outbox_pending{destination=%q} %d\n", name, stats[name].Pending)
	}
	header(w, "forms_relay_outbox_oldest_pending_seconds", "gauge", "Age of the oldest waiting delivery; 0 when none.")
	for _, name := range names {
		age := 0.0
		if oldest := stats[name].OldestPending; !oldest.IsZero() {
			age = max(now.Sub(oldest).Seconds(), 0)
		}
		fmt.Fprintf(w, "forms_relay_outbox_oldest_pending_seconds{destination=%q} %.0f\n", name, age)
	}
	header(w, "forms_relay_outbox_failed", "gauge", "Deliveries given up on, awaiting requeue.")
	for _, name := range names {
		fmt.Fprintf(w, "forms_relay_outbox_failed{destination=%q} %d\n", name, stats[name].Failed)
	}
}

func header(w io.Writer, name, kind, help string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

type pairCount struct {
	key [2]string
	n   uint64
}

func sortedPairs(m map[[2]string]uint64) []pairCount {
	out := make([]pairCount, 0, len(m))
	for k, n := range m {
		out = append(out, pairCount{k, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].key[0] != out[j].key[0] {
			return out[i].key[0] < out[j].key[0]
		}
		return out[i].key[1] < out[j].key[1]
	})
	return out
}
