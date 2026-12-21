package forms

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder is a Destination that remembers what it was asked to deliver and
// fails as instructed.
type recorder struct {
	mu   sync.Mutex
	got  []Delivery
	fail func(attempt int) error // attempt counts from 1 across all deliveries
}

func (r *recorder) Deliver(_ context.Context, d Delivery) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, d)
	if r.fail != nil {
		return r.fail(len(r.got))
	}
	return nil
}

func (r *recorder) deliveries() []Delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Delivery(nil), r.got...)
}

func (r *recorder) count(kind DeliveryKind) int {
	n := 0
	for _, d := range r.deliveries() {
		if d.Kind == kind {
			n++
		}
	}
	return n
}

// testRouting builds a validated Routing from destination types and routes.
// Secrets resolve to placeholders; tests deliver to recorders, not the network.
func testRouting(t *testing.T, types map[string]string, routes ...Route) Routing {
	t.Helper()
	r := Routing{Destinations: map[string]DestinationConfig{}, Routes: routes}
	for name, typ := range types {
		r.Destinations[name] = map[string]DestinationConfig{
			"telegram": {Type: "telegram", TokenEnv: "TOKEN", ChatID: "1"},
			"discord":  {Type: "discord", URLEnv: "URL"},
			"webhook":  {Type: "webhook", URL: "https://hooks.example/forms"},
		}[typ]
	}
	if err := r.validate(func(string) string { return "https://discord.example/api/webhooks/1/token" }); err != nil {
		t.Fatalf("test routing: %v", err)
	}
	return r
}

// testConfig mirrors what LoadConfig produces in production, so a test never
// passes only because a struct literal left a new gate at its zero value. It
// routes everything to one chat destination, "chat".
func testConfig(t *testing.T) Config {
	return Config{
		Sites:           map[string]string{"example": "https://example.com"},
		RequireOrigin:   true,
		DuplicateWindow: 10 * time.Minute,
		BurstWindow:     10 * time.Second,
		BurstLimit:      5,
		Routing:         testRouting(t, map[string]string{"chat": "telegram"}, Route{To: []string{"chat"}}),
	}
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// newTestServerWith builds a server whose every destination is a recorder.
func newTestServerWith(t *testing.T, cfg Config) (*Server, *Store, map[string]*recorder) {
	t.Helper()
	store := openTestStore(t)
	recorders := map[string]*recorder{}
	dests := map[string]Destination{}
	for name := range cfg.Routing.Destinations {
		recorders[name] = &recorder{}
		dests[name] = recorders[name]
	}
	s, err := newServer(cfg, store, dests, nil, quiet)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	return s, store, recorders
}

// drain runs the dispatcher until nothing is pending.
func drain(t *testing.T, s *Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stats, err := s.store.OutboxStats()
		if err != nil {
			t.Fatalf("outbox stats: %v", err)
		}
		pending := 0
		for _, st := range stats {
			pending += st.Pending
		}
		if pending == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("outbox did not drain")
}

func metricsText(t *testing.T, s *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.MetricsHandler(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	return rec.Body.String()
}

func newTestServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	s, store, _ := newTestServerWith(t, testConfig(t))
	return s, store
}

func withOrigin(extra map[string]string) map[string]string {
	h := map[string]string{"Origin": "https://example.com"}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func mustCount(t *testing.T, store *Store, site string, outcome Outcome) int {
	t.Helper()
	n, err := store.CountByOutcome(site, outcome)
	if err != nil {
		t.Fatalf("count %s/%s: %v", site, outcome, err)
	}
	return n
}

func postForm(s *Server, values url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/contact", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestContactHappyPathJSON(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada Lovelace"},
		"email": {"ada@example.com"},
	}, withOrigin(map[string]string{"Accept": "application/json"}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"sent"`) {
		t.Fatalf("body = %s, want sent", rec.Body.String())
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 1 {
		t.Fatalf("sent rows = %d, want 1", n)
	}
}

func TestContactUnknownSite(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"evil"},
		"name":  {"Ada"},
		"email": {"ada@example.com"},
	}, withOrigin(map[string]string{"Accept": "application/json"}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "unknown_site") {
		t.Fatalf("body = %s, want unknown_site", rec.Body.String())
	}
	// Even a rejected, unknown-site attempt must be logged.
	if n := mustCount(t, store, "evil", OutcomeUnknownSite); n != 1 {
		t.Fatalf("unknown_site rows = %d, want 1", n)
	}
}

func TestContactInvalidEmail(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada"},
		"email": {"not-an-email"},
	}, withOrigin(map[string]string{"Accept": "application/json"}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "invalid") {
		t.Fatalf("body = %s, want invalid", rec.Body.String())
	}
	if n := mustCount(t, store, "example", OutcomeInvalid); n != 1 {
		t.Fatalf("invalid rows = %d, want 1", n)
	}
}

func TestContactHoneypotSilentlyAccepts(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":            {"example"},
		"name":            {"Ada"},
		"email":           {"ada@example.com"},
		"company_website": {"http://spam.example"},
	}, withOrigin(map[string]string{"Accept": "application/json"}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("body = %s, want accepted", rec.Body.String())
	}
	// Spam is logged, but never stored as a real (sent) message.
	if n := mustCount(t, store, "example", OutcomeHoneypot); n != 1 {
		t.Fatalf("honeypot rows = %d, want 1", n)
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 0 {
		t.Fatalf("sent rows = %d, want 0", n)
	}
}

func TestContactNoJSRedirect(t *testing.T) {
	s, _ := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":     {"example"},
		"name":     {"Ada Lovelace"},
		"email":    {"ada@example.com"},
		"returnTo": {"/contact.html"},
	}, withOrigin(nil))

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if want := "https://example.com/contact.html?contact=sent"; loc != want {
		t.Fatalf("Location = %q, want %q", loc, want)
	}
}

func TestContactRejectsForeignReturnTo(t *testing.T) {
	s, _ := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":     {"example"},
		"name":     {"Ada Lovelace"},
		"email":    {"ada@example.com"},
		"returnTo": {"https://evil.example/phish"},
	}, withOrigin(nil))

	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://example.com/") {
		t.Fatalf("Location = %q, want redirect to site origin, not foreign host", loc)
	}
}

func TestCORSReflectsKnownOrigin(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodOptions, "/api/contact", nil)
	req.Header.Set("Origin", "https://example.com")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Fatalf("ACAO = %q, want the known origin", got)
	}
}

func TestCORSIgnoresUnknownOrigin(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodOptions, "/api/contact", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("ACAO = %q, want empty for unknown origin", got)
	}
}

func TestHealthChecksSQLiteOnBothPaths(t *testing.T) {
	s, _ := newTestServer(t)
	for _, path := range []string{"/healthz", "/api/contact/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"ok":true`) ||
			!strings.Contains(rec.Body.String(), `"commit":`) {
			t.Fatalf("%s body = %s, want health and build identity", path, rec.Body.String())
		}
	}
}

// --- same-site enforcement -------------------------------------------------

// Every spam message that has ever reached Telegram was a POST replayed
// straight at the API with no Origin. This is the control that stops it.
func TestContactRejectsSubmissionWithNoOriginOrReferer(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"RobertSiz"},
		"email": {"bot@example.net"},
	}, map[string]string{"Accept": "application/json"})

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "bad_origin") {
		t.Fatalf("body = %s, want bad_origin", rec.Body.String())
	}
	// Rejected, but still recorded: the evidence is the point.
	if n := mustCount(t, store, "example", OutcomeBadOrigin); n != 1 {
		t.Fatalf("bad_origin rows = %d, want 1", n)
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 0 {
		t.Fatalf("sent rows = %d, want 0", n)
	}
}

func TestContactRejectsForeignOrigin(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada Lovelace"},
		"email": {"ada@example.com"},
	}, map[string]string{"Accept": "application/json", "Origin": "https://evil.example"})

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if n := mustCount(t, store, "example", OutcomeBadOrigin); n != 1 {
		t.Fatalf("bad_origin rows = %d, want 1", n)
	}
}

// The exact shape of the four spam messages that reached Telegram between
// 2026-09-04 and 2026-09-06: no Origin, a forged same-site Referer.
func TestContactRejectsForgedSameSiteReferer(t *testing.T) {
	s, store := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":    {"example"},
		"name":    {"Promo Bot"},
		"email":   {"bot@example.net"},
		"message": {"A $25,000 promo code for the bold https://telegra.ph/Win"},
	}, map[string]string{"Accept": "application/json", "Referer": "https://example.com/contact.html"})

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if n := mustCount(t, store, "example", OutcomeBadOrigin); n != 1 {
		t.Fatalf("bad_origin rows = %d, want 1", n)
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 0 {
		t.Fatalf("sent rows = %d, want 0", n)
	}
}

// With the fallback switched back on, that same request is accepted again --
// the escape hatch has to actually work.
func TestContactAcceptsRefererWhenFallbackEnabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.AllowRefererFallback = true
	s, store, _ := newTestServerWith(t, cfg)

	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada Lovelace"},
		"email": {"ada@example.com"},
	}, map[string]string{"Accept": "application/json", "Referer": "https://example.com/contact.html"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 1 {
		t.Fatalf("sent rows = %d, want 1", n)
	}
}

func TestContactRejectsForeignReferer(t *testing.T) {
	s, _ := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada Lovelace"},
		"email": {"ada@example.com"},
	}, map[string]string{"Accept": "application/json", "Referer": "https://evil.example/x"})

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

// The kill switch must actually restore the old behaviour, because it is the
// thing standing between a false positive and a week of dropped leads.
func TestRequireOriginKillSwitchAcceptsBarePost(t *testing.T) {
	cfg := testConfig(t)
	cfg.RequireOrigin = false
	s, store, _ := newTestServerWith(t, cfg)

	rec := postForm(s, url.Values{
		"site":  {"example"},
		"name":  {"Ada Lovelace"},
		"email": {"ada@example.com"},
	}, map[string]string{"Accept": "application/json"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with the check disabled", rec.Code)
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 1 {
		t.Fatalf("sent rows = %d, want 1", n)
	}
}

// A bad_origin rejection redirects into the claimed site rather than dumping
// JSON, so a real visitor caught by a false positive sees the page's own error.
func TestBadOriginRedirectsNoJSVisitorToSite(t *testing.T) {
	s, _ := newTestServer(t)
	rec := postForm(s, url.Values{
		"site":     {"example"},
		"name":     {"Ada Lovelace"},
		"email":    {"ada@example.com"},
		"returnTo": {"/contact.html"},
	}, nil)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if want := "https://example.com/contact.html?contact=bad_origin"; rec.Header().Get("Location") != want {
		t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), want)
	}
}

// --- duplicate suppression -------------------------------------------------

// The promo-code bot posted five byte-identical messages in two seconds.
func TestIdenticalRepeatIsStoredButNotifiedOnce(t *testing.T) {
	s, store := newTestServer(t)
	values := url.Values{
		"site":    {"example"},
		"name":    {"Promo Bot"},
		"email":   {"promo@example.net"},
		"message": {"THE LUCKY CHARM A $25,000 PROMO CODE"},
	}
	for i := 0; i < 5; i++ {
		rec := postForm(s, values, withOrigin(map[string]string{"Accept": "application/json"}))
		// The client is never told it was deduplicated.
		if rec.Code != http.StatusOK {
			t.Fatalf("post %d: status = %d, want 200", i, rec.Code)
		}
	}
	if n := mustCount(t, store, "example", OutcomeSent); n != 1 {
		t.Fatalf("sent rows = %d, want 1 (only the first notifies)", n)
	}
	if n := mustCount(t, store, "example", OutcomeDuplicate); n != 4 {
		t.Fatalf("duplicate rows = %d, want 4", n)
	}
}

// --- the conference-booth case ---------------------------------------------

// Twenty different people queueing at a booth all share one NAT address and
// submit within seconds of each other. Not one of them may be rejected,
// deduplicated, or dropped: every submission must be stored as a real one.
func TestManyDistinctVisitorsBehindOneIPAreAllKept(t *testing.T) {
	s, store := newTestServer(t)
	const visitors = 20

	for i := 0; i < visitors; i++ {
		rec := postForm(s, url.Values{
			"site":    {"example"},
			"name":    {fmt.Sprintf("Visitor %d", i)},
			"email":   {fmt.Sprintf("visitor%d@example.com", i)},
			"message": {fmt.Sprintf("Great talk, let's follow up (%d)", i)},
		}, withOrigin(map[string]string{
			"Accept":          "application/json",
			"X-Forwarded-For": "203.0.113.9", // one shared booth address
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("visitor %d: status = %d, want 200; body=%s", i, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"status":"sent"`) {
			t.Fatalf("visitor %d: body = %s, want sent", i, rec.Body.String())
		}
	}

	if n := mustCount(t, store, "example", OutcomeSent); n != visitors {
		t.Fatalf("sent rows = %d, want %d -- a shared IP must never cost a submission", n, visitors)
	}
	for _, unwanted := range []Outcome{OutcomeDuplicate, OutcomeBadOrigin} {
		if n := mustCount(t, store, "example", unwanted); n != 0 {
			t.Fatalf("%s rows = %d, want 0", unwanted, n)
		}
	}
}

// Burst control may collapse chat messages, but the operator is still told
// something -- silence would lose the lead just as surely as a rejection --
// and a machine destination is never short-changed.
func TestBurstCoalescesChatsButNotMachines(t *testing.T) {
	cfg := testConfig(t)
	cfg.Routing = testRouting(t, map[string]string{"chat": "telegram", "bus": "webhook"},
		Route{To: []string{"chat", "bus"}})
	s, store, dests := newTestServerWith(t, cfg)
	const posts = 12

	for i := 0; i < posts; i++ {
		postForm(s, url.Values{
			"site":    {"example"},
			"name":    {fmt.Sprintf("Person %d", i)},
			"email":   {fmt.Sprintf("p%d@example.com", i)},
			"message": {fmt.Sprintf("message %d", i)},
		}, withOrigin(map[string]string{
			"Accept":          "application/json",
			"X-Forwarded-For": "198.51.100.7",
		}))
	}
	drain(t, s)

	if n := mustCount(t, store, "example", OutcomeSent); n != posts {
		t.Fatalf("sent rows = %d, want %d", n, posts)
	}
	if n := dests["chat"].count(KindSubmission); n != cfg.BurstLimit {
		t.Fatalf("individual chat messages = %d, want the burst limit %d", n, cfg.BurstLimit)
	}
	if n := dests["chat"].count(KindBurstNotice); n != 1 {
		t.Fatalf("burst digests = %d, want exactly 1 per window", n)
	}
	if n := dests["bus"].count(KindSubmission); n != posts {
		t.Fatalf("machine destination got %d events, want all %d", n, posts)
	}
	last := dests["bus"].deliveries()[posts-1].Submission
	if !slices.Contains(last.SpamSignals, SignalBurst) {
		t.Fatalf("machine destination cannot see the burst: signals = %v", last.SpamSignals)
	}
	if want := fmt.Sprintf(`forms_relay_notifications_total{destination="chat",result="coalesced"} %d`, posts-cfg.BurstLimit); !strings.Contains(metricsText(t, s), want) {
		t.Fatalf("metrics missing %s\n%s", want, metricsText(t, s))
	}
}

// A burst whose first over-limit message is routed away from a chat must not
// use up that chat's digest: the chat would then hear nothing at all about the
// messages that are coalesced for it afterwards.
func TestBurstDigestReachesEveryChatThatIsCoalesced(t *testing.T) {
	cfg := testConfig(t)
	cfg.BurstLimit = 1
	cfg.Routing = testRouting(t,
		map[string]string{"inbox": "telegram", "sales": "discord", "triage": "webhook"},
		Route{Name: "suspect", When: Match{MinSpamScore: intp(50)}, To: []string{"triage"}, Stop: true},
		Route{Name: "sales", When: Match{Topic: []string{"sales"}}, To: []string{"sales"}},
		Route{Name: "everything", To: []string{"inbox"}},
	)
	s, _, dests := newTestServerWith(t, cfg)
	post := func(name, topic, message string) {
		postForm(s, url.Values{
			"site": {"example"}, "name": {name}, "email": {"ada@example.com"}, "topic": {topic}, "message": {message},
		}, withOrigin(map[string]string{"Accept": "application/json", "User-Agent": "Mozilla/5.0", "X-Forwarded-For": "198.51.100.7"}))
	}
	post("First", "", "hello")                                               // under the limit: delivered as itself
	post("Spammy", "", "http://a.example http://b.example http://c.example") // over the limit, off to triage
	post("Third", "", "a question")                                          // over the limit, for the inbox
	post("Fourth", "sales", "another question")                              // over the limit, for sales and the inbox
	drain(t, s)

	if n := dests["inbox"].count(KindSubmission); n != 1 {
		t.Fatalf("inbox got %d individual messages, want 1", n)
	}
	if n := dests["inbox"].count(KindBurstNotice); n != 1 {
		t.Fatalf("inbox got %d digests, want 1: its coalesced messages went unannounced", n)
	}
	if n := dests["sales"].count(KindBurstNotice); n != 1 {
		t.Fatalf("sales got %d digests, want its own", n)
	}
	if n := dests["triage"].count(KindSubmission); n != 1 {
		t.Fatalf("triage got %d events, want the spammy one", n)
	}
}

// A flood from many addresses is no burst from any one of them, but it still
// must not pour into a chat message by message.
func TestChatIsNotFloodedFromManyAddresses(t *testing.T) {
	s, store, dests := newTestServerWith(t, testConfig(t))
	const posts = 25
	for i := range posts {
		postForm(s, url.Values{
			"site": {"example"}, "name": {fmt.Sprintf("Person %d", i)}, "email": {fmt.Sprintf("p%d@example.com", i)},
		}, withOrigin(map[string]string{"Accept": "application/json", "X-Forwarded-For": fmt.Sprintf("198.51.100.%d", i)}))
	}
	drain(t, s)
	if n := mustCount(t, store, "example", OutcomeSent); n != posts {
		t.Fatalf("sent rows = %d, want %d", n, posts)
	}
	if n := dests["chat"].count(KindSubmission); n != chatFloodLimit {
		t.Fatalf("individual chat messages = %d, want the flood limit %d", n, chatFloodLimit)
	}
	if n := dests["chat"].count(KindBurstNotice); n != 1 {
		t.Fatalf("digests = %d, want 1", n)
	}
}

// One address bursting on one site must not coalesce what it sends to another.
func TestBurstIsCountedPerSite(t *testing.T) {
	cfg := testConfig(t)
	cfg.BurstLimit = 1
	cfg.Sites["client"] = "https://client.example"
	cfg.Routing = testRouting(t, map[string]string{"chat": "telegram", "channel": "discord"},
		Route{When: Match{Site: []string{"client"}}, To: []string{"channel"}, Stop: true},
		Route{To: []string{"chat"}})
	s, _, dests := newTestServerWith(t, cfg)
	post := func(site, origin, name string) {
		postForm(s, url.Values{"site": {site}, "name": {name}, "email": {"ada@example.com"}},
			map[string]string{"Accept": "application/json", "Origin": origin, "X-Forwarded-For": "198.51.100.7"})
	}
	post("example", "https://example.com", "One")
	post("client", "https://client.example", "Two")
	post("client", "https://client.example", "Three")
	drain(t, s)

	if n := dests["chat"].count(KindSubmission); n != 1 {
		t.Fatalf("chat got %d messages, want 1", n)
	}
	if got := dests["channel"].deliveries(); len(got) != 2 || got[0].Kind != KindSubmission || got[1].Kind != KindBurstNotice {
		t.Fatalf("channel got %+v, want its first message and then a digest", got)
	}
}

// --- fragment redirects ----------------------------------------------------

func TestFragmentSiteRedirectsToFragment(t *testing.T) {
	cfg := testConfig(t)
	cfg.FragmentSites = map[string]bool{"example": true}
	s, _, _ := newTestServerWith(t, cfg)

	ok := postForm(s, url.Values{"site": {"example"}, "name": {"Ada Lovelace"}, "email": {"ada@example.com"}}, withOrigin(nil))
	if ok.Code != http.StatusSeeOther || ok.Header().Get("Location") != "https://example.com/#contact-sent" {
		t.Fatalf("success: %d to %q", ok.Code, ok.Header().Get("Location"))
	}
	bad := postForm(s, url.Values{"site": {"example"}, "name": {"A"}, "email": {"nope"}}, withOrigin(nil))
	if bad.Code != http.StatusSeeOther || bad.Header().Get("Location") != "https://example.com/#contact-error" {
		t.Fatalf("failure: %d to %q", bad.Code, bad.Header().Get("Location"))
	}
}

// --- routing ---------------------------------------------------------------

// A site no route covers is stored, counted, and delivered nowhere.
func TestUnroutedSubmissionIsStoredAndCounted(t *testing.T) {
	cfg := testConfig(t)
	cfg.Sites["client"] = "https://client.example"
	cfg.Routing = testRouting(t, map[string]string{"channel": "discord"},
		Route{When: Match{Site: []string{"client"}}, To: []string{"channel"}})
	s, store, dests := newTestServerWith(t, cfg)
	rec := postForm(s, url.Values{"site": {"example"}, "name": {"Ada Lovelace"}, "email": {"ada@example.com"}},
		withOrigin(map[string]string{"Accept": "application/json"}))
	drain(t, s)

	if rec.Code != http.StatusOK || mustCount(t, store, "example", OutcomeSent) != 1 {
		t.Fatalf("status %d, sent rows %d; want it accepted and stored", rec.Code, mustCount(t, store, "example", OutcomeSent))
	}
	if n := len(dests["channel"].deliveries()); n != 0 {
		t.Fatalf("delivered %d times to a destination no route named", n)
	}
	if want := `forms_relay_unrouted_total{site="example"} 1`; !strings.Contains(metricsText(t, s), want) {
		t.Fatalf("metrics missing %s", want)
	}
}

func intp(n int) *int { return &n }

// The reason routing exists: a doubtful message goes to triage instead of the
// inbox, a sales enquiry reaches sales as well as the inbox, and nothing is
// dropped on the way.
func TestSubmissionsAreRoutedByScoreAndContent(t *testing.T) {
	cfg := testConfig(t)
	cfg.Routing = testRouting(t,
		map[string]string{"inbox": "telegram", "sales": "discord", "triage": "webhook"},
		Route{Name: "suspect", When: Match{MinSpamScore: intp(50)}, To: []string{"triage"}, Stop: true},
		Route{Name: "sales", When: Match{Message: `(?i)\bpricing\b|\bquote\b`}, To: []string{"sales"}},
		Route{Name: "everything", To: []string{"inbox"}},
	)
	s, _, dests := newTestServerWith(t, cfg)
	post := func(name, message string) {
		t.Helper()
		rec := postForm(s, url.Values{
			"site": {"example"}, "name": {name}, "email": {"ada@example.com"}, "message": {message},
		}, withOrigin(map[string]string{"Accept": "application/json", "User-Agent": "Mozilla/5.0"}))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body=%s", name, rec.Code, rec.Body.String())
		}
	}
	post("Plain", "Hello, I enjoyed the article.")
	post("Buyer", "Could you send a quote for 40 seats?")
	post("Spammer", "Cheap pills http://a.example http://b.example http://c.example")
	drain(t, s)

	names := func(r *recorder) []string {
		var out []string
		for _, d := range r.deliveries() {
			out = append(out, d.Submission.Value("name"))
		}
		slices.Sort(out)
		return out
	}
	if got := names(dests["inbox"]); !slices.Equal(got, []string{"Buyer", "Plain"}) {
		t.Fatalf("inbox got %v, want Buyer and Plain", got)
	}
	if got := names(dests["sales"]); !slices.Equal(got, []string{"Buyer"}) {
		t.Fatalf("sales got %v, want Buyer", got)
	}
	if got := names(dests["triage"]); !slices.Equal(got, []string{"Spammer"}) {
		t.Fatalf("triage got %v, want Spammer only", got)
	}
	if want := `forms_relay_route_matches_total{route="suspect"} 1`; !strings.Contains(metricsText(t, s), want) {
		t.Fatalf("metrics missing %s", want)
	}
}

func TestDuplicateIsNotDeliveredAgain(t *testing.T) {
	s, _, dests := newTestServerWith(t, testConfig(t))
	for range 3 {
		postForm(s, url.Values{
			"site": {"example"}, "name": {"Ada Lovelace"}, "email": {"ada@example.com"}, "message": {"same"},
		}, withOrigin(map[string]string{"Accept": "application/json"}))
	}
	drain(t, s)
	if n := len(dests["chat"].deliveries()); n != 1 {
		t.Fatalf("deliveries = %d, want 1", n)
	}
}

// --- metrics ---------------------------------------------------------------

func TestMetricsPublishZeroSeriesAtBoot(t *testing.T) {
	s, _ := newTestServer(t)
	out := metricsText(t, s)

	want := []string{"forms_relay_build_info{", `forms_relay_route_matches_total{route="route-1"} 0`,
		`forms_relay_outbox_pending{destination="chat"} 0`, `forms_relay_outbox_failed{destination="chat"} 0`}
	for _, outcome := range AllOutcomes {
		want = append(want, fmt.Sprintf("forms_relay_submissions_total{site=%q,outcome=%q} 0", "example", string(outcome)))
	}
	for _, result := range allResults {
		want = append(want, fmt.Sprintf("forms_relay_notifications_total{destination=%q,result=%q} 0", "chat", result))
	}
	for _, line := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("metrics missing %s\n%s", line, out)
		}
	}
}

// The site field is visitor input until it has matched a configured site. It
// must not be able to create metric series.
func TestMetricsDoNotTakeLabelsFromVisitors(t *testing.T) {
	s, _ := newTestServer(t)
	for _, site := range []string{"made-up-1", "made-up-2"} {
		postForm(s, url.Values{"site": {site}, "name": {"Bot"}, "email": {"b@example.com"}},
			withOrigin(map[string]string{"Accept": "application/json"}))
		postForm(s, url.Values{"site": {site}, "name": {"Bot"}, "email": {"b@example.com"}, "company_website": {"x"}},
			withOrigin(map[string]string{"Accept": "application/json"}))
	}
	out := metricsText(t, s)
	if strings.Contains(out, "made-up") {
		t.Fatalf("a visitor-chosen site became a label:\n%s", out)
	}
	for _, want := range []string{
		`forms_relay_submissions_total{site="unknown",outcome="unknown_site"} 2`,
		`forms_relay_submissions_total{site="unknown",outcome="honeypot"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics missing %s\n%s", want, out)
		}
	}
}

func TestMetricsCountRejections(t *testing.T) {
	s, _ := newTestServer(t)
	postForm(s, url.Values{
		"site": {"example"}, "name": {"Bot"}, "email": {"b@example.com"},
	}, map[string]string{"Accept": "application/json"})

	if out := metricsText(t, s); !strings.Contains(out, `forms_relay_submissions_total{site="example",outcome="bad_origin"} 1`) {
		t.Fatalf("bad_origin not counted:\n%s", out)
	}
}
