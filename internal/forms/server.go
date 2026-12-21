package forms

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AlhasanIQ/forms-relay/internal/buildinfo"
	"github.com/nats-io/nats.go"
)

// defaultTopic is recorded when a form does not send one.
const defaultTopic = "contact"

// unknownSite is the metric label for submissions naming no configured site.
const unknownSite = "unknown"

// A chat is sent at most chatFloodLimit individual messages per
// chatFloodWindow, whoever they come from; beyond that it gets digests. This
// bounds what a distributed flood can post into a channel.
const (
	chatFloodLimit  = 10
	chatFloodWindow = 10 * time.Second
)

// Server accepts submissions over HTTP, stores them with the deliveries they
// are owed, and runs the dispatcher that makes those deliveries.
type Server struct {
	cfg        Config
	store      *Store
	dispatcher *Dispatcher
	log        *slog.Logger
	// burst counts accepted submissions per site and address, flood counts the
	// messages each chat is sent whoever they are from, and notice gates the
	// one digest a chat gets per site in place of the individual messages. None of them
	// ever rejects a submission. All are in memory: their windows are seconds
	// long, so there is nothing worth carrying across a restart.
	burst        *window
	flood        *window
	notice       *window
	bus          *bus // nil unless deliveries go through NATS
	metrics      *metrics
	originToSite map[string]string // canonical origin -> site name (for CORS)
}

// NewServer builds a Server and connects its destinations.
func NewServer(cfg Config, store *Store, log *slog.Logger) (*Server, error) {
	dests := make(map[string]Destination, len(cfg.Routing.Destinations))
	for name, dc := range cfg.Routing.Destinations {
		dest, err := newDestination(dc)
		if err != nil {
			return nil, fmt.Errorf("destination %q: %w", name, err)
		}
		dests[name] = dest
	}
	var nc *nats.Conn
	if cfg.NATSURL != "" {
		var err error
		if nc, err = connectNATS(cfg.NATSURL, log); err != nil {
			return nil, fmt.Errorf("FORMS_NATS_URL: %w", err)
		}
	}
	return newServer(cfg, store, dests, nc, log)
}

// newServer wires a server to the given destinations. With a NATS connection,
// deliveries go through JetStream; with nil, the outbox makes them directly.
func newServer(cfg Config, store *Store, dests map[string]Destination, nc *nats.Conn, log *slog.Logger) (*Server, error) {
	if cfg.Routing.fallback == nil {
		return nil, errors.New("routing was not validated: it has no default form")
	}
	originToSite := make(map[string]string, len(cfg.Sites))
	for name, origin := range cfg.Sites {
		originToSite[origin] = name
	}
	s := &Server{
		cfg:          cfg,
		store:        store,
		log:          log,
		burst:        newWindow(cfg.BurstWindow, cfg.BurstLimit),
		flood:        newWindow(chatFloodWindow, chatFloodLimit),
		notice:       newWindow(cfg.BurstWindow, 1),
		originToSite: originToSite,
	}
	routes := make([]string, len(cfg.Routing.Routes))
	for i, rt := range cfg.Routing.Routes {
		routes[i] = rt.Name
	}
	s.metrics = newMetrics(s.SiteNames(), cfg.Routing.destinationNames(), routes)
	if nc == nil {
		s.dispatcher = newDispatcher(store, dests, s.metrics, log)
		return s, nil
	}
	var err error
	if s.bus, err = newBus(nc, cfg.NATSStream, cfg.NATSSubject, store, dests, s.metrics, log); err != nil {
		return nil, err
	}
	s.dispatcher = newDispatcher(store, s.bus.publishers(), s.metrics, log)
	s.dispatcher.handoff = true
	return s, nil
}

// Run delivers queued submissions until ctx is cancelled. Deliveries left
// pending by an earlier run are picked up first.
func (s *Server) Run(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.burst.cleanup()
				s.flood.cleanup()
				s.notice.cleanup()
			}
		}
	}()
	if s.bus == nil {
		s.dispatcher.Run(ctx)
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() { s.dispatcher.Run(ctx) })
	wg.Go(func() { s.bus.Run(ctx) })
	wg.Wait()
	s.bus.Close()
}

// SiteNames returns the configured site identifiers, sorted.
func (s *Server) SiteNames() []string {
	names := make([]string, 0, len(s.cfg.Sites))
	for name := range s.cfg.Sites {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MetricsHandler exposes build identity, submission counters and outbox depth
// to Prometheus.
func (s *Server) MetricsHandler(w http.ResponseWriter, _ *http.Request) {
	outbox, err := s.store.OutboxStats()
	if err != nil {
		s.log.Error("read outbox stats", "err", err)
		http.Error(w, "outbox unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.writeTo(w, outbox, time.Now())
}

// Handler returns the HTTP router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/contact/healthz", s.handleHealth)
	mux.HandleFunc("/api/contact", s.handleContact)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if err := s.store.Health(); err != nil {
		s.log.Error("health check failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "commit": buildinfo.Commit,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "commit": buildinfo.Commit,
	})
}

func (s *Server) handleContact(w http.ResponseWriter, r *http.Request) {
	// CORS: reflect the Origin only when it belongs to a configured site.
	if origin := strings.TrimRight(r.Header.Get("Origin"), "/"); origin != "" {
		if _, ok := s.originToSite[origin]; ok {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Accept")
			h.Set("Access-Control-Max-Age", "86400")
		}
	}

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	asJSON := wantsJSON(r)

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var err error
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(ct, "multipart/form-data") {
		err = r.ParseMultipartForm(maxBodyBytes)
	} else {
		err = r.ParseForm()
	}
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		// Nothing of an oversized request is stored: it was not read.
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "status": "too_large"})
		return
	}

	returnTo := r.FormValue("returnTo")
	site := normalizeText(r.FormValue("site"), 40)
	siteOrigin, known := s.cfg.Sites[site]

	// Capture every field of every submission up front so the whole attempt is
	// logged regardless of outcome. An unknown site has no form of its own, so
	// what it sent is read with the default one.
	form := s.cfg.Routing.form(site)
	fields, problems := form.read(r.Form)
	sub := Submission{
		Site:      site,
		Topic:     normalizeText(r.FormValue("topic"), maxTopicLength),
		Fields:    fields,
		IP:        clientIP(r),
		UserAgent: normalizeText(r.UserAgent(), 512),
		Origin:    strings.TrimRight(r.Header.Get("Origin"), "/"),
		Referer:   normalizeText(r.Referer(), 512),
		Honeypot:  strings.TrimSpace(r.FormValue(form.Honeypot)) != "",
	}
	if sub.Topic == "" {
		sub.Topic = defaultTopic
	}

	// Honeypot: log as spam, then silently accept so the bot gets no signal.
	if sub.Honeypot {
		s.record(sub, OutcomeHoneypot)
		s.ok(w, r, asJSON, siteOrigin, returnTo, "accepted")
		return
	}

	if !known {
		s.record(sub, OutcomeUnknownSite)
		// Origin unknown, so we cannot safely redirect; always JSON here.
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "status": "unknown_site"})
		return
	}

	// Same-site check: a browser attaches Origin to every POST it makes, so a
	// request without one did not come from the site's own form. This is the
	// control that separates a replayed direct POST from a real visitor, and
	// unlike an IP rule it cannot punish one visitor for another's address.
	if s.cfg.RequireOrigin && !fromSite(sub.Origin, sub.Referer, siteOrigin, s.cfg.AllowRefererFallback) {
		s.record(sub, OutcomeBadOrigin)
		s.fail(w, r, asJSON, siteOrigin, returnTo, http.StatusForbidden, "bad_origin")
		return
	}

	if len(problems) > 0 {
		s.record(sub, OutcomeInvalid)
		if asJSON {
			// A script can show each problem beside its input. A browser
			// without one is sent back with the status alone.
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "status": "invalid", "errors": problems})
			return
		}
		s.fail(w, r, asJSON, siteOrigin, returnTo, http.StatusBadRequest, "invalid")
		return
	}

	// Persistence must succeed before we report success: the submission and
	// every delivery it is owed are committed together, so from here on a
	// crash, a restart or a destination outage delays the message but cannot
	// lose it.
	var planned []PlannedDelivery
	var routes, coalesced []string
	duplicate, err := s.store.Accept(&sub, fingerprint(sub), s.cfg.DuplicateWindow, func(sub *Submission) []PlannedDelivery {
		planned, routes, coalesced = s.plan(sub)
		return planned
	})
	if err != nil {
		// Deliberately not counted as a submission outcome: nothing was
		// stored. The health endpoint's quick_check is what surfaces this.
		s.log.Error("store submission failed", "site", sub.Site, "err", err)
		s.fail(w, r, asJSON, siteOrigin, returnTo, http.StatusInternalServerError, "server_error")
		return
	}
	if duplicate {
		// An identical repeat is stored but not announced twice. The visitor
		// is told the same thing as the first time: we do have their message.
		s.metrics.recordSubmission(sub.Site, OutcomeDuplicate)
		s.ok(w, r, asJSON, siteOrigin, returnTo, "sent")
		return
	}

	s.metrics.recordSubmission(sub.Site, OutcomeSent)
	s.metrics.recordRoutes(sub.Site, routes)
	woken := make([]string, len(planned))
	for i, p := range planned {
		woken[i] = p.Destination
	}
	for _, name := range coalesced {
		s.metrics.recordNotification(name, resultCoalesced)
	}
	s.dispatcher.Wake(woken...)
	s.log.Info("accepted", "event", sub.EventID, "site", sub.Site, "spam_score", sub.SpamScore,
		"routes", routes, "destinations", woken)

	s.ok(w, r, asJSON, siteOrigin, returnTo, "sent")
}

// plan scores a submission and decides its deliveries. It runs inside the
// store's transaction, so it only touches memory.
//
// Burst control applies to chats alone and only ever collapses messages. A
// chat is over its limit when one address has sent the site more than the
// burst limit, or when the chat itself has been sent more than chatFloodLimit
// messages from anyone. It then gets one digest per window in place of each
// message, and the names of the chats whose message was folded away are
// returned as coalesced. Machine destinations always receive the event; a
// burst is visible to them as a spam signal.
func (s *Server) plan(sub *Submission) (planned []PlannedDelivery, routes, coalesced []string) {
	burst := sub.IP != "" && s.burst.exceeded(sub.Site+"\x00"+sub.IP)
	sub.SpamScore, sub.SpamSignals = scoreSpam(*sub, burst)

	destinations, routes := s.cfg.Routing.resolve(sub)
	for _, name := range destinations {
		if !s.cfg.Routing.Destinations[name].chat() || !(burst || s.flood.exceeded(name)) {
			planned = append(planned, PlannedDelivery{name, KindSubmission})
			continue
		}
		coalesced = append(coalesced, name)
		// The digest is owed to each chat separately: a burst whose first
		// messages were routed elsewhere must still be announced to a chat
		// the later ones reach.
		if !s.notice.exceeded(name + "\x00" + sub.Site) {
			planned = append(planned, PlannedDelivery{name, KindBurstNotice})
		}
	}
	return planned, routes, coalesced
}

// fingerprint identifies a submission by what it says, not by who sent it, so
// a queue of different people sharing one NAT address never collides -- only
// the same content posted again does.
func fingerprint(sub Submission) string {
	h := sha256.New()
	write := func(v string) {
		h.Write([]byte(strings.ToLower(v)))
		h.Write([]byte{0})
	}
	write(sub.Site)
	for _, f := range sub.Fields {
		write(f.Name)
		write(f.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// record logs a rejected submission on a best-effort basis; a logging failure
// here must not change the response the client already earned.
func (s *Server) record(sub Submission, outcome Outcome) {
	sub.Outcome = outcome
	// The site field is visitor input here; only configured names may become
	// a metric label, or anyone could mint series without bound.
	site := sub.Site
	if _, known := s.cfg.Sites[site]; !known {
		site = unknownSite
	}
	s.metrics.recordSubmission(site, outcome)
	if err := s.store.Log(sub); err != nil {
		s.log.Error("store submission failed", "site", sub.Site, "outcome", outcome, "err", err)
	}
}

// ok responds with success, either JSON or a 303 redirect back to the site.
func (s *Server) ok(w http.ResponseWriter, r *http.Request, asJSON bool, siteOrigin, returnTo, status string) {
	if asJSON || siteOrigin == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status})
		return
	}
	if s.fragment(siteOrigin) {
		http.Redirect(w, r, siteOrigin+"/#contact-sent", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, buildReturn(siteOrigin, returnTo, status), http.StatusSeeOther)
}

// fail responds with an error, either JSON or a 303 redirect carrying the status.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, asJSON bool, siteOrigin, returnTo string, code int, status string) {
	if asJSON {
		writeJSON(w, code, map[string]any{"ok": false, "status": status})
		return
	}
	if s.fragment(siteOrigin) {
		http.Redirect(w, r, siteOrigin+"/#contact-error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, buildReturn(siteOrigin, returnTo, status), http.StatusSeeOther)
}

// fragment reports whether the site at origin takes its result as a fragment.
func (s *Server) fragment(origin string) bool {
	return s.cfg.FragmentSites[s.originToSite[origin]]
}

// buildReturn constructs the redirect target within the site's own origin,
// tagged with ?contact=<status>. returnTo is honored only if it stays on that
// origin (absolute same-origin URL, or a safe relative path).
func buildReturn(siteOrigin, returnTo, status string) string {
	base := siteOrigin + "/"
	if returnTo != "" {
		if u, err := url.Parse(returnTo); err == nil {
			switch {
			case u.IsAbs():
				if strings.TrimRight(u.Scheme+"://"+u.Host, "/") == siteOrigin {
					base = siteOrigin + ensureLeadingSlash(u.Path)
				}
			case strings.HasPrefix(returnTo, "/") && !strings.HasPrefix(returnTo, "//"):
				base = siteOrigin + returnTo
			}
		}
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "contact=" + url.QueryEscape(status)
}

func ensureLeadingSlash(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		return xrip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
