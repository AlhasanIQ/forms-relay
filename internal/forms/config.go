package forms

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the relay's runtime configuration. The environment configures the
// service itself; an optional routing file says where submissions go.
type Config struct {
	Addr        string
	MetricsAddr string
	DBPath      string

	// Sites maps a site identifier (e.g. "example") to its canonical origin
	// (e.g. "https://example.com"). Only listed sites may submit, and the
	// origin is used for the same-site check, CORS and no-JS redirects.
	Sites map[string]string

	// RequireOrigin rejects submissions that do not prove they came from the
	// claimed site's own page. Browsers send Origin on every POST, including
	// plain form submissions, so this costs real visitors nothing -- but it is
	// a switch rather than a constant because the cost of being wrong is a
	// rejected lead.
	RequireOrigin bool

	// AllowRefererFallback accepts a same-site Referer when Origin is absent.
	// Off by default: Referer is as easy to forge as any other header, and no
	// browser needs the fallback. See fromSite.
	AllowRefererFallback bool

	// DuplicateWindow suppresses delivery of a repeat of an identical
	// submission. Keyed by content, never by IP.
	DuplicateWindow time.Duration

	// BurstWindow and BurstLimit bound how many individual chat messages one
	// address can trigger. Exceeding them never rejects and never discards:
	// the submission is stored as normal and one digest replaces the messages.
	BurstWindow time.Duration
	BurstLimit  int

	// FragmentSites are the sites whose no-JS redirect reports the result as
	// a URL fragment (/#contact-sent, /#contact-error) instead of a query
	// parameter. A static page can react to a fragment with CSS :target alone.
	FragmentSites map[string]bool

	// Routing is where submissions are delivered. It comes from the file named
	// by FORMS_CONFIG, or from TELEGRAM_* and FORMS_DISCORD_* without one.
	Routing Routing

	// NATSURL, when set, moves deliveries through NATS JetStream: the outbox
	// publishes each one to NATSSubject.<destination> in NATSStream, and a
	// durable consumer per destination makes it, acknowledging on success.
	// Unset, the outbox makes deliveries itself.
	NATSURL     string
	NATSStream  string
	NATSSubject string
}

// sitePattern is what a site name may be: it is sent as a form field, capped
// at 40 characters on intake, and used as a metric label.
var sitePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

var (
	streamPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	subjectPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// LoadConfig reads configuration from the environment and, if FORMS_CONFIG is
// set, the routing file it names. The README documents every variable.
func LoadConfig() (Config, error) {
	c := Config{
		Addr:        envOr("FORMS_ADDR", ":4400"),
		MetricsAddr: strings.TrimSpace(os.Getenv("FORMS_METRICS_ADDR")),
		DBPath:      envOr("FORMS_DB_PATH", "data/forms.db"),
		Sites:       map[string]string{},
	}

	raw := strings.TrimSpace(os.Getenv("FORMS_SITES"))
	if raw == "" {
		return c, fmt.Errorf("FORMS_SITES is required (comma-separated name=origin pairs)")
	}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, origin, ok := strings.Cut(pair, "=")
		name = strings.TrimSpace(name)
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if !ok || !sitePattern.MatchString(name) || originOf(origin) == "" {
			return c, fmt.Errorf("invalid FORMS_SITES entry: %q (want name=origin, such as example=https://example.com)", pair)
		}
		c.Sites[name] = origin
	}
	if len(c.Sites) == 0 {
		return c, fmt.Errorf("FORMS_SITES parsed to zero sites")
	}

	var err error
	if c.RequireOrigin, err = envBool("FORMS_REQUIRE_ORIGIN", true); err != nil {
		return c, err
	}
	if c.AllowRefererFallback, err = envBool("FORMS_ALLOW_REFERER_FALLBACK", false); err != nil {
		return c, err
	}
	if c.DuplicateWindow, err = envDuration("FORMS_DUPLICATE_WINDOW", 10*time.Minute); err != nil {
		return c, err
	}
	if c.BurstWindow, err = envDuration("FORMS_BURST_WINDOW", 10*time.Second); err != nil {
		return c, err
	}
	if c.BurstLimit, err = envInt("FORMS_BURST_LIMIT", 5); err != nil {
		return c, err
	}
	if c.BurstLimit < 1 {
		return c, fmt.Errorf("FORMS_BURST_LIMIT must be at least 1, got %d", c.BurstLimit)
	}

	c.FragmentSites = map[string]bool{}
	for _, site := range strings.Split(os.Getenv("FORMS_FRAGMENT_SITES"), ",") {
		if site = strings.TrimSpace(site); site == "" {
			continue
		}
		if _, ok := c.Sites[site]; !ok {
			return c, fmt.Errorf("FORMS_FRAGMENT_SITES: site %q is not in FORMS_SITES", site)
		}
		c.FragmentSites[site] = true
	}

	c.NATSURL = strings.TrimSpace(os.Getenv("FORMS_NATS_URL"))
	c.NATSStream = envOr("FORMS_NATS_STREAM", "FORMS_RELAY")
	c.NATSSubject = envOr("FORMS_NATS_SUBJECT", "forms.deliver")
	if !subjectPattern.MatchString(c.NATSSubject) || !streamPattern.MatchString(c.NATSStream) {
		return c, fmt.Errorf("FORMS_NATS_STREAM must be a name without dots or spaces, and FORMS_NATS_SUBJECT dot-separated tokens without wildcards")
	}

	if path := strings.TrimSpace(os.Getenv("FORMS_CONFIG")); path != "" {
		c.Routing, err = LoadRouting(path)
	} else {
		c.Routing, err = routingFromEnv(os.Getenv, c.Sites)
	}
	if err != nil {
		return c, err
	}
	for _, f := range c.Routing.Forms {
		for _, site := range f.Sites {
			if _, ok := c.Sites[site]; !ok {
				return c, fmt.Errorf("form: site %q is not in FORMS_SITES", site)
			}
		}
	}
	for i := range c.Routing.Routes {
		for _, site := range c.Routing.Routes[i].When.Site {
			if _, ok := c.Sites[site]; !ok {
				return c, fmt.Errorf("route %q: site %q is not in FORMS_SITES", c.Routing.Routes[i].Name, site)
			}
		}
	}
	return c, nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def, fmt.Errorf("invalid %s: %q (want a boolean)", key, raw)
	}
	return v, nil
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return def, fmt.Errorf("invalid %s: %q (want a duration like 10m)", key, raw)
	}
	if v < 0 {
		return def, fmt.Errorf("invalid %s: %q (must not be negative)", key, raw)
	}
	return v, nil
}

func envInt(key string, def int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def, fmt.Errorf("invalid %s: %q (want an integer)", key, raw)
	}
	return v, nil
}
