package forms

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// DestinationConfig describes one place submissions can be delivered to. Which
// fields apply depends on Type; see the README for the per-type reference.
//
// Secrets are never written in the routing file. A field ending in _env names
// the environment variable that holds the value.
type DestinationConfig struct {
	Type string `toml:"type"` // telegram | discord | webhook

	TokenEnv  string `toml:"token_env"`  // telegram, discord: bot token
	ChatID    string `toml:"chat_id"`    // telegram: chat to post in
	ChannelID string `toml:"channel_id"` // discord: channel the bot posts in
	ThreadID  string `toml:"thread_id"`  // telegram topic or discord webhook thread
	URL       string `toml:"url"`        // webhook
	URLEnv    string `toml:"url_env"`    // discord, webhook: URL holding a credential
	SecretEnv string `toml:"secret_env"` // webhook: HMAC-SHA256 signing key

	// Resolved from the *_env fields by validate.
	token, url, secret string
}

// chat reports whether the destination is read by people. Chats get burst
// coalescing; machine destinations receive every event.
func (d DestinationConfig) chat() bool {
	return d.Type == "telegram" || d.Type == "discord"
}

// Match is the condition of a route. Every field that is set must hold; a list
// holds when any of its values does. The zero Match holds for everything.
type Match struct {
	Site         []string `toml:"site"`
	Topic        []string `toml:"topic"`
	MinSpamScore *int     `toml:"min_spam_score"`
	MaxSpamScore *int     `toml:"max_spam_score"`
	SpamSignal   []string `toml:"spam_signal"`

	// Regular expressions (RE2 syntax) searched for in a field's value, by
	// field name.
	Fields map[string]string `toml:"fields"`
	// Shorthand for the same condition on the default form's fields.
	Name    string `toml:"name"`
	Email   string `toml:"email"`
	Company string `toml:"company"`
	Message string `toml:"message"`

	fields []fieldMatch // every condition above, compiled, in name order
}

type fieldMatch struct {
	name string
	expr string
	re   *regexp.Regexp
}

// fieldExprs gathers the field conditions, shorthand included. A field named
// both ways is reported in clash.
func (m *Match) fieldExprs() (exprs map[string]string, clash []string) {
	exprs = map[string]string{}
	for name, expr := range m.Fields {
		exprs[name] = expr
	}
	for _, f := range [][2]string{{"name", m.Name}, {"email", m.Email}, {"company", m.Company}, {"message", m.Message}} {
		if f[1] == "" {
			continue
		}
		if _, twice := exprs[f[0]]; twice {
			clash = append(clash, f[0])
		}
		exprs[f[0]] = f[1]
	}
	return exprs, clash
}

func (m *Match) unconditional() bool {
	return len(m.Site) == 0 && len(m.Topic) == 0 && m.MinSpamScore == nil && m.MaxSpamScore == nil &&
		len(m.SpamSignal) == 0 && len(m.Fields) == 0 &&
		m.Name == "" && m.Email == "" && m.Company == "" && m.Message == ""
}

func (m *Match) matches(sub *Submission) bool {
	if len(m.Site) > 0 && !slices.Contains(m.Site, sub.Site) {
		return false
	}
	if len(m.Topic) > 0 && !slices.Contains(m.Topic, sub.Topic) {
		return false
	}
	if m.MinSpamScore != nil && sub.SpamScore < *m.MinSpamScore {
		return false
	}
	if m.MaxSpamScore != nil && sub.SpamScore > *m.MaxSpamScore {
		return false
	}
	if len(m.SpamSignal) > 0 && !slices.ContainsFunc(m.SpamSignal, func(s string) bool {
		return slices.Contains(sub.SpamSignals, s)
	}) {
		return false
	}
	for _, f := range m.fields {
		if !f.re.MatchString(sub.Value(f.name)) {
			return false
		}
	}
	return true
}

// Route sends the submissions matching When to every destination in To.
type Route struct {
	Name string   `toml:"name"`
	When Match    `toml:"when"`
	To   []string `toml:"to"`
	// Stop ends evaluation when this route matches, so later routes do not
	// also receive the submission.
	Stop bool `toml:"stop"`
}

// Routing is the content of the routing file: what each site's form accepts,
// where submissions can go, and which of them go where.
type Routing struct {
	Forms        []FormConfig                 `toml:"forms"`
	Destinations map[string]DestinationConfig `toml:"destinations"`
	Routes       []Route                      `toml:"routes"`

	// Resolved from Forms by validate: the form of every site that has its
	// own, and the one every other site uses.
	siteForms map[string]*FormConfig
	fallback  *FormConfig
}

// form returns the form a site's submissions are read with.
func (r *Routing) form(site string) *FormConfig {
	if f, ok := r.siteForms[site]; ok {
		return f
	}
	return r.fallback
}

// forms lists the distinct forms in use, the default one first.
func (r *Routing) forms() []*FormConfig {
	out := []*FormConfig{r.fallback}
	for i := range r.Forms {
		if f := &r.Forms[i]; f != r.fallback {
			out = append(out, f)
		}
	}
	return out
}

// LoadRouting reads and validates a routing file.
func LoadRouting(path string) (Routing, error) {
	var r Routing
	md, err := toml.DecodeFile(path, &r)
	if err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return r, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := r.validate(os.Getenv); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	// A submission no route matches would be stored and never announced. In a
	// file that names destinations, that is a mistake, so the file must end by
	// saying where everything else goes.
	if n := len(r.Routes); len(r.Destinations) > 0 && (n == 0 || !r.Routes[n-1].When.unconditional()) {
		return r, fmt.Errorf("%s: the last route must have no \"when\", so that every submission is delivered somewhere", path)
	}
	return r, nil
}

// routingFromEnv is the routing used when no file is configured:
//
//   - FORMS_DISCORD_SITE, FORMS_DISCORD_CHANNEL_ID and FORMS_DISCORD_BOT_TOKEN
//     send one site's submissions to a Discord channel, and nowhere else;
//   - TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID send every other submission to a
//     Telegram chat.
//
// A site that neither covers is stored and not delivered.
func routingFromEnv(getenv func(string) string, sites map[string]string) (Routing, error) {
	r := Routing{Destinations: map[string]DestinationConfig{}}
	get := func(key string) string { return strings.TrimSpace(getenv(key)) }

	site, channel, token := get("FORMS_DISCORD_SITE"), get("FORMS_DISCORD_CHANNEL_ID"), get("FORMS_DISCORD_BOT_TOKEN")
	if site != "" || channel != "" || token != "" {
		if _, ok := sites[site]; !ok || channel == "" || token == "" {
			return r, errors.New("FORMS_DISCORD_SITE, FORMS_DISCORD_CHANNEL_ID and FORMS_DISCORD_BOT_TOKEN go together, and the site must be in FORMS_SITES")
		}
		r.Destinations["discord"] = DestinationConfig{Type: "discord", TokenEnv: "FORMS_DISCORD_BOT_TOKEN", ChannelID: channel}
		r.Routes = append(r.Routes, Route{Name: "discord", When: Match{Site: []string{site}}, To: []string{"discord"}, Stop: true})
	}
	if get("TELEGRAM_BOT_TOKEN") != "" && get("TELEGRAM_CHAT_ID") != "" {
		r.Destinations["telegram"] = DestinationConfig{Type: "telegram", TokenEnv: "TELEGRAM_BOT_TOKEN", ChatID: get("TELEGRAM_CHAT_ID")}
		r.Routes = append(r.Routes, Route{Name: "telegram", To: []string{"telegram"}})
	}
	err := r.validate(getenv)
	return r, err
}

func (r *Routing) destinationNames() []string { return sortedKeys(r.Destinations) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var (
	namePattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	snowflakePattern = regexp.MustCompile(`^[0-9]{17,20}$`)
)

// validate resolves secrets and rejects anything that would misroute at
// runtime, so a bad file stops the service at boot instead of losing a message
// later.
func (r *Routing) validate(getenv func(string) string) error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	r.siteForms, r.fallback = map[string]*FormConfig{}, nil
	for i := range r.Forms {
		f := &r.Forms[i]
		where := "the default form"
		if len(f.Sites) > 0 {
			where = "form for " + strings.Join(f.Sites, ", ")
		}
		if err := f.validate(where); err != nil {
			errs = append(errs, err)
		}
		if len(f.Sites) == 0 {
			if r.fallback != nil {
				fail("two forms name no sites; only one can be the default")
			}
			r.fallback = f
		}
		for _, site := range f.Sites {
			if r.siteForms[site] != nil {
				fail("site %q has two forms", site)
			}
			r.siteForms[site] = f
		}
	}
	if r.fallback == nil {
		builtin := defaultForm()
		r.fallback = &builtin
	}
	declared := map[string]bool{}
	for _, f := range r.forms() {
		for _, c := range f.Fields {
			declared[c.Name] = true
		}
	}

	for _, name := range r.destinationNames() {
		d := r.Destinations[name]
		if !namePattern.MatchString(name) {
			fail("destination %q: name must match %s", name, namePattern)
		}
		env := func(field, key string) string {
			if key == "" {
				return ""
			}
			v := strings.TrimSpace(getenv(key))
			if v == "" {
				fail("destination %q: %s names %s, which is empty or unset", name, field, key)
			}
			return v
		}
		d.token, d.secret = env("token_env", d.TokenEnv), env("secret_env", d.SecretEnv)
		d.url = d.URL
		if d.URLEnv != "" {
			if d.URL != "" {
				fail("destination %q: set url or url_env, not both", name)
			}
			d.url = env("url_env", d.URLEnv)
		}
		need := func(ok bool, what string) {
			if !ok {
				fail("destination %q: type %s requires %s", name, d.Type, what)
			}
		}
		// The value is never echoed: a URL may be a credential.
		checkURL := func(raw string, schemes ...string) {
			if raw == "" {
				return // already reported as missing
			}
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" || !slices.Contains(schemes, u.Scheme) {
				fail("destination %q: URL must be %s://host…", name, strings.Join(schemes, ":// or "))
			}
		}
		if d.URL != "" && d.Type != "webhook" {
			fail("destination %q: type %s takes no url", name, d.Type)
		}
		switch d.Type {
		case "telegram":
			need(d.TokenEnv != "", "token_env")
			need(d.ChatID != "", "chat_id")
			if _, err := strconv.ParseInt(d.ThreadID, 10, 64); d.ThreadID != "" && err != nil {
				fail("destination %q: thread_id %q is not a number", name, d.ThreadID)
			}
		case "discord":
			// A bot posting in a channel, or a channel webhook: one or the other.
			bot, hook := d.TokenEnv != "" || d.ChannelID != "", d.URLEnv != ""
			switch {
			case bot == hook:
				fail("destination %q: type discord requires either token_env and channel_id, or url_env", name)
			case bot:
				need(d.TokenEnv != "", "token_env")
				if !snowflakePattern.MatchString(d.ChannelID) {
					fail("destination %q: channel_id must be a numeric Discord channel ID", name)
				}
				if d.ThreadID != "" {
					fail("destination %q: thread_id applies to a webhook; for a bot, use the thread's ID as channel_id", name)
				}
			default:
				checkURL(d.url, "http", "https")
				if d.ThreadID != "" && !snowflakePattern.MatchString(d.ThreadID) {
					fail("destination %q: thread_id must be a numeric Discord thread ID", name)
				}
			}
		case "webhook":
			need(d.URL != "" || d.URLEnv != "", "url or url_env")
			checkURL(d.url, "http", "https")
		default:
			fail("destination %q: unknown type %q (telegram, discord, webhook)", name, d.Type)
		}
		r.Destinations[name] = d
	}

	seen := map[string]bool{}
	for i := range r.Routes {
		rt := &r.Routes[i]
		if rt.Name == "" {
			rt.Name = fmt.Sprintf("route-%d", i+1)
		}
		if !namePattern.MatchString(rt.Name) {
			fail("route %q: name must match %s", rt.Name, namePattern)
		}
		if seen[rt.Name] {
			fail("route %q: defined twice", rt.Name)
		}
		seen[rt.Name] = true
		if len(rt.To) == 0 {
			fail("route %q: \"to\" lists no destinations", rt.Name)
		}
		for _, to := range rt.To {
			if _, ok := r.Destinations[to]; !ok {
				fail("route %q: unknown destination %q", rt.Name, to)
			}
		}
		for _, s := range rt.When.SpamSignal {
			if _, ok := spamWeights[s]; !ok {
				fail("route %q: unknown spam_signal %q", rt.Name, s)
			}
		}
		exprs, clash := rt.When.fieldExprs()
		for _, name := range clash {
			fail("route %q: field %q has two conditions", rt.Name, name)
		}
		rt.When.fields = nil
		for _, name := range sortedKeys(exprs) {
			// A condition on a field no form has would never hold, and the
			// route would silently match nothing.
			if !declared[name] {
				fail("route %q: no form declares a field %q", rt.Name, name)
			}
			re, err := regexp.Compile(exprs[name])
			if err != nil {
				fail("route %q: when.%s: %v", rt.Name, name, err)
				continue
			}
			rt.When.fields = append(rt.When.fields, fieldMatch{name, exprs[name], re})
		}
	}
	return errors.Join(errs...)
}

// resolve returns the destinations a submission goes to, in first-match order
// without repeats, and the names of the routes that matched.
func (r *Routing) resolve(sub *Submission) (destinations, routes []string) {
	for i := range r.Routes {
		rt := &r.Routes[i]
		if !rt.When.matches(sub) {
			continue
		}
		routes = append(routes, rt.Name)
		for _, to := range rt.To {
			if !slices.Contains(destinations, to) {
				destinations = append(destinations, to)
			}
		}
		if rt.Stop {
			break
		}
	}
	return destinations, routes
}

// Describe renders the effective configuration for the check command. It
// never prints a secret.
func (c Config) Describe() string {
	var b strings.Builder
	b.WriteString("sites\n")
	for _, name := range sortedKeys(c.Sites) {
		fmt.Fprintf(&b, "  %-16s %s\n", name, c.Sites[name])
	}
	b.WriteString("forms\n")
	for _, f := range c.Routing.forms() {
		who := "every other site"
		if len(f.Sites) > 0 {
			who = strings.Join(f.Sites, ", ")
		} else if len(c.Routing.siteForms) == 0 {
			who = "every site"
		}
		fmt.Fprintf(&b, "  %s (honeypot %s)\n", who, f.Honeypot)
		for _, field := range f.Fields {
			fmt.Fprintf(&b, "    %-16s %s\n", field.Name, field.describe())
		}
	}
	b.WriteString("destinations\n")
	for _, name := range c.Routing.destinationNames() {
		fmt.Fprintf(&b, "  %-16s %s\n", name, c.Routing.Destinations[name].Type)
	}
	if len(c.Routing.Destinations) == 0 {
		b.WriteString("  (none: submissions are stored but not delivered)\n")
	}
	b.WriteString("delivery\n")
	if c.NATSURL == "" {
		b.WriteString("  from the SQLite outbox\n")
	} else {
		fmt.Fprintf(&b, "  through NATS JetStream, stream %s, subjects %s.<destination>\n", c.NATSStream, c.NATSSubject)
	}
	b.WriteString("routes\n")
	for _, rt := range c.Routing.Routes {
		when := "everything"
		if !rt.When.unconditional() {
			when = rt.When.String()
		}
		stop := ""
		if rt.Stop {
			stop = " (stop)"
		}
		fmt.Fprintf(&b, "  %-16s %s -> %s%s\n", rt.Name, when, strings.Join(rt.To, ", "), stop)
	}
	return b.String()
}

// String renders the conditions of a match, joined by "and".
func (m *Match) String() string {
	var parts []string
	list := func(label string, values []string) {
		if len(values) > 0 {
			parts = append(parts, label+" in ["+strings.Join(values, ", ")+"]")
		}
	}
	list("site", m.Site)
	list("topic", m.Topic)
	if m.MinSpamScore != nil {
		parts = append(parts, fmt.Sprintf("spam score >= %d", *m.MinSpamScore))
	}
	if m.MaxSpamScore != nil {
		parts = append(parts, fmt.Sprintf("spam score <= %d", *m.MaxSpamScore))
	}
	list("spam signal", m.SpamSignal)
	for _, f := range m.fields {
		parts = append(parts, fmt.Sprintf("%s ~ /%s/", f.name, f.expr))
	}
	return strings.Join(parts, " and ")
}
