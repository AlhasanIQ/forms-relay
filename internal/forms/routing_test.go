package forms

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeRouting(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routing.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The example shipped in the repository must stay loadable.
func TestExampleRoutingFileIsValid(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:token")
	t.Setenv("DISCORD_BOT_TOKEN", "token")
	t.Setenv("PRESS_DISCORD_WEBHOOK_URL", "https://discord.example/api/webhooks/1/token")
	t.Setenv("TRIAGE_WEBHOOK_SECRET", "secret")
	r, err := LoadRouting("../../routing.example.toml")
	if err != nil {
		t.Fatalf("routing.example.toml: %v", err)
	}
	spam := Submission{Site: "example", SpamScore: 80}
	if dests, _ := r.resolve(&spam); !slices.Equal(dests, []string{"triage"}) {
		t.Fatalf("a high-scoring submission went to %v, want triage only", dests)
	}
	// The example environment must name every site the example routing does.
	env, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(env), "\n") {
		if sites, ok := strings.CutPrefix(line, "FORMS_SITES="); ok {
			t.Setenv("FORMS_SITES", sites)
		}
	}
	t.Setenv("FORMS_CONFIG", "../../routing.example.toml")
	if _, err := LoadConfig(); err != nil {
		t.Fatalf(".env.example with routing.example.toml: %v", err)
	}

	sales := Submission{Site: "example", Fields: contact("message", "Can I get a quote?")}
	if dests, _ := r.resolve(&sales); !slices.Equal(dests, []string{"sales", "inbox"}) {
		t.Fatalf("a sales enquiry went to %v, want sales and inbox", dests)
	}
}

func TestLoadRoutingRejectsMistakesAtBoot(t *testing.T) {
	t.Setenv("TOKEN", "secret")
	const inbox = `
[destinations.inbox]
type = "telegram"
token_env = "TOKEN"
chat_id = "1"
`
	cases := []struct{ name, body, want string }{
		{"misspelled key", inbox + "[[routes]]\nto = [\"inbox\"]\nstpo = true\n", "unknown keys: routes.stpo"},
		{"unknown destination", inbox + "[[routes]]\nto = [\"inbx\"]\n", `unknown destination "inbx"`},
		{"unknown type", "[destinations.x]\ntype = \"slack\"\n", `unknown type "slack"`},
		{"missing field", "[destinations.x]\ntype = \"telegram\"\ntoken_env = \"TOKEN\"\n[[routes]]\nto=[\"x\"]\n", "requires chat_id"},
		{"unset secret", "[destinations.x]\ntype = \"discord\"\nurl_env = \"NOPE\"\n[[routes]]\nto=[\"x\"]\n", "NOPE, which is empty or unset"},
		{"bad regex", inbox + "[[routes]]\nto = [\"inbox\"]\nwhen = { message = \"(\" }\n[[routes]]\nto = [\"inbox\"]\n", "when.message"},
		{"unknown signal", inbox + "[[routes]]\nto = [\"inbox\"]\nwhen = { spam_signal = [\"vibes\"] }\n[[routes]]\nto = [\"inbox\"]\n", `unknown spam_signal "vibes"`},
		{"route to nowhere", inbox + "[[routes]]\nto = []\n", "lists no destinations"},
		{"no catch-all", inbox + "[[routes]]\nto = [\"inbox\"]\nwhen = { site = [\"example\"] }\n", `last route must have no "when"`},
		{"catch-all not last", inbox + "[[routes]]\nto = [\"inbox\"]\n[[routes]]\nto = [\"inbox\"]\nwhen = { site = [\"example\"] }\n", `last route must have no "when"`},
		{"destinations but no routes", inbox, `last route must have no "when"`},
		{"url without scheme", "[destinations.x]\ntype = \"webhook\"\nurl = \"hooks.example/forms\"\n[[routes]]\nto=[\"x\"]\n", "URL must be http:// or https://host"},
		{"discord bot and webhook", "[destinations.x]\ntype = \"discord\"\nurl_env = \"TOKEN\"\ntoken_env = \"TOKEN\"\nchannel_id = \"123456789012345678\"\n[[routes]]\nto=[\"x\"]\n", "either token_env and channel_id, or url_env"},
		{"discord bot with url", "[destinations.x]\ntype = \"discord\"\nurl = \"https://discord.example/hook\"\ntoken_env = \"TOKEN\"\nchannel_id = \"123456789012345678\"\n[[routes]]\nto=[\"x\"]\n", "takes no url"},
		{"discord neither", "[destinations.x]\ntype = \"discord\"\n[[routes]]\nto=[\"x\"]\n", "either token_env and channel_id, or url_env"},
		{"discord channel", "[destinations.x]\ntype = \"discord\"\ntoken_env = \"TOKEN\"\nchannel_id = \"general\"\n[[routes]]\nto=[\"x\"]\n", "numeric Discord channel ID"},
		{"telegram thread", inbox + "thread_id = \"general\"\n[[routes]]\nto = [\"inbox\"]\n", "is not a number"},
	}
	for _, tc := range cases {
		_, err := LoadRouting(writeRouting(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadRoutingNeverEchoesSecrets(t *testing.T) {
	t.Setenv("TOKEN", "123456:very-secret")
	t.Setenv("HOOK", "discord.example/api/webhooks/1/very-secret") // no scheme
	_, err := LoadRouting(writeRouting(t, `
[destinations.x]
type = "telegram"
token_env = "TOKEN"
[destinations.y]
type = "discord"
url_env = "HOOK"
`))
	if err == nil || strings.Contains(err.Error(), "very-secret") {
		t.Fatalf("err = %v; want an error that does not contain a credential", err)
	}
}

// The environment that configured the relay before routing files existed must
// keep meaning what it meant: one site's enquiries go to its Discord channel
// and never to Telegram, and everything else goes to Telegram.
func TestRoutingFromEnvKeepsDiscordSiteOutOfTelegram(t *testing.T) {
	sites := map[string]string{"example": "https://example.com", "client": "https://client.example"}
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN": "t", "TELEGRAM_CHAT_ID": "1",
		"FORMS_DISCORD_SITE": "client", "FORMS_DISCORD_CHANNEL_ID": "123456789012345678", "FORMS_DISCORD_BOT_TOKEN": "b",
	}
	getenv := func(k string) string { return env[k] }
	r, err := routingFromEnv(getenv, sites)
	if err != nil {
		t.Fatalf("routingFromEnv: %v", err)
	}
	if dests, _ := r.resolve(&Submission{Site: "client"}); !slices.Equal(dests, []string{"discord"}) {
		t.Fatalf("the Discord site went to %v, want Discord alone", dests)
	}
	if dests, _ := r.resolve(&Submission{Site: "example"}); !slices.Equal(dests, []string{"telegram"}) {
		t.Fatalf("another site went to %v, want Telegram alone", dests)
	}

	// With Discord alone, other sites are stored and delivered nowhere.
	delete(env, "TELEGRAM_BOT_TOKEN")
	if r, err = routingFromEnv(getenv, sites); err != nil {
		t.Fatalf("routingFromEnv: %v", err)
	}
	if dests, _ := r.resolve(&Submission{Site: "example"}); len(dests) != 0 {
		t.Fatalf("another site went to %v, want nowhere", dests)
	}

	// Partial or unsafe Discord settings stop the service.
	for name, edit := range map[string]func(){
		"no token":          func() { env["FORMS_DISCORD_BOT_TOKEN"] = "" },
		"channel not an id": func() { env["FORMS_DISCORD_CHANNEL_ID"] = "../channels" },
		"site not allowed":  func() { env["FORMS_DISCORD_SITE"] = "other" },
		"site missing":      func() { env["FORMS_DISCORD_SITE"] = "" },
	} {
		saved := maps.Clone(env)
		edit()
		if _, err := routingFromEnv(getenv, sites); err == nil {
			t.Errorf("%s: accepted", name)
		}
		env = saved
	}

	// Nothing configured is valid: the relay stores and delivers nowhere.
	r, err = routingFromEnv(func(string) string { return "" }, sites)
	if err != nil || len(r.Destinations) != 0 || len(r.Routes) != 0 {
		t.Fatalf("empty env: %+v, %v", r, err)
	}
}

func TestMatch(t *testing.T) {
	sub := Submission{
		Site: "example", Topic: "press",
		Fields:    contact("name", "Ada", "email", "ada@corp.example", "company", "Analytical Engines", "message", "Invoice 42 is overdue"),
		SpamScore: 30, SpamSignals: []string{SignalLink},
	}
	r := Routing{
		Destinations: map[string]DestinationConfig{"d": {Type: "webhook", URL: "https://hooks.example"}},
		Routes: []Route{
			{Name: "site", When: Match{Site: []string{"other", "example"}}, To: []string{"d"}},
			{Name: "wrong-site", When: Match{Site: []string{"other"}}, To: []string{"d"}},
			{Name: "topic", When: Match{Topic: []string{"press"}}, To: []string{"d"}},
			{Name: "score-range", When: Match{MinSpamScore: intp(30), MaxSpamScore: intp(30)}, To: []string{"d"}},
			{Name: "too-low", When: Match{MinSpamScore: intp(31)}, To: []string{"d"}},
			{Name: "too-high", When: Match{MaxSpamScore: intp(29)}, To: []string{"d"}},
			{Name: "signal", When: Match{SpamSignal: []string{SignalBurst, SignalLink}}, To: []string{"d"}},
			{Name: "wrong-signal", When: Match{SpamSignal: []string{SignalBurst}}, To: []string{"d"}},
			{Name: "regex", When: Match{Message: `(?i)invoice`, Email: `@corp\.example$`, Company: "Engines", Name: "^Ada$"}, To: []string{"d"}},
			{Name: "all-must-hold", When: Match{Message: `(?i)invoice`, Site: []string{"other"}}, To: []string{"d"}},
			{Name: "rest", To: []string{"d"}},
		},
	}
	if err := r.validate(func(string) string { return "" }); err != nil {
		t.Fatalf("validate: %v", err)
	}
	dests, routes := r.resolve(&sub)
	if want := []string{"site", "topic", "score-range", "signal", "regex", "rest"}; !slices.Equal(routes, want) {
		t.Fatalf("matched %v, want %v", routes, want)
	}
	if !slices.Equal(dests, []string{"d"}) {
		t.Fatalf("destinations = %v, want d once however many routes name it", dests)
	}
}
