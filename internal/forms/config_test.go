package forms

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigDefaultsEnforceOrigin(t *testing.T) {
	t.Setenv("FORMS_SITES", "example=https://example.com")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.RequireOrigin {
		t.Fatal("RequireOrigin must default to true; the default is the control")
	}
	if cfg.AllowRefererFallback {
		t.Fatal("the Referer fallback must default to off; bots live on that path")
	}
	if cfg.DuplicateWindow != 10*time.Minute {
		t.Fatalf("DuplicateWindow = %v, want 10m", cfg.DuplicateWindow)
	}
	if cfg.BurstWindow != 10*time.Second || cfg.BurstLimit != 5 {
		t.Fatalf("burst = %v/%d, want 10s/5", cfg.BurstWindow, cfg.BurstLimit)
	}
}

func TestLoadConfigKillSwitch(t *testing.T) {
	t.Setenv("FORMS_SITES", "example=https://example.com")
	t.Setenv("FORMS_REQUIRE_ORIGIN", "false")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.RequireOrigin {
		t.Fatal("FORMS_REQUIRE_ORIGIN=false must disable the check")
	}
}

// A typo in a tunable must stop the service, not silently fall back to a
// default that quietly changes how submissions are handled.
func TestLoadConfigRejectsMalformedTunables(t *testing.T) {
	for _, c := range []struct{ key, value string }{
		{"FORMS_REQUIRE_ORIGIN", "yes-please"},
		{"FORMS_ALLOW_REFERER_FALLBACK", "sometimes"},
		{"FORMS_DUPLICATE_WINDOW", "ten minutes"},
		{"FORMS_BURST_WINDOW", "-5s"},
		{"FORMS_BURST_LIMIT", "0"},
		{"FORMS_BURST_LIMIT", "many"},
	} {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			t.Setenv("FORMS_SITES", "example=https://example.com")
			t.Setenv(c.key, c.value)
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("LoadConfig accepted %s=%q", c.key, c.value)
			}
		})
	}
}

func TestLoadConfigRejectsUnusableSites(t *testing.T) {
	for _, sites := range []string{
		"example",                     // no origin
		"example=example.com",         // origin without a scheme
		"my site=https://example.com", // a name no form field could carry cleanly
		strings.Repeat("x", 41) + "=https://example.com", // longer than intake keeps
	} {
		t.Setenv("FORMS_SITES", sites)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("FORMS_SITES=%q was accepted", sites)
		}
	}
}

func TestLoadConfigRoutingFile(t *testing.T) {
	t.Setenv("FORMS_SITES", "example=https://example.com")
	t.Setenv("HOOK_URL", "https://discord.example/api/webhooks/1/token")
	file := func(site string) string {
		return writeRouting(t, `
[destinations.team]
type = "discord"
url_env = "HOOK_URL"

[[routes]]
when = { site = ["`+site+`"] }
to = ["team"]

[[routes]]
to = ["team"]
`)
	}

	t.Setenv("FORMS_CONFIG", file("example"))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.Routing.Destinations["team"].Type; got != "discord" || len(cfg.Routing.Routes) != 2 {
		t.Fatalf("routing not loaded from FORMS_CONFIG: %+v", cfg.Routing)
	}
	if strings.Contains(cfg.Describe(), "token") {
		t.Fatalf("Describe prints a credential:\n%s", cfg.Describe())
	}

	// A route for a site that cannot submit would never match; say so at boot.
	t.Setenv("FORMS_CONFIG", file("exmaple"))
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), `site "exmaple" is not in FORMS_SITES`) {
		t.Fatalf("err = %v, want the misspelled site reported", err)
	}
}

// With no routing file, the environment that configured the first release
// still delivers everything to Telegram.
func TestLoadConfigWithoutRoutingFileUsesTelegramEnv(t *testing.T) {
	t.Setenv("FORMS_SITES", "example=https://example.com")
	t.Setenv("FORMS_CONFIG", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:token")
	t.Setenv("TELEGRAM_CHAT_ID", "-100")
	t.Setenv("FORMS_DISCORD_SITE", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	dests, _ := cfg.Routing.resolve(&Submission{Site: "example"})
	if len(dests) != 1 || cfg.Routing.Destinations[dests[0]].Type != "telegram" {
		t.Fatalf("destinations = %v (%+v), want Telegram alone", dests, cfg.Routing.Destinations)
	}
}

func TestLoadConfigFragmentSitesAndNATS(t *testing.T) {
	t.Setenv("FORMS_SITES", "example=https://example.com,onepage=https://onepage.example")
	t.Setenv("FORMS_FRAGMENT_SITES", "onepage")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.FragmentSites["onepage"] || cfg.FragmentSites["example"] {
		t.Fatalf("FragmentSites = %v", cfg.FragmentSites)
	}
	if cfg.NATSURL != "" || cfg.NATSStream != "FORMS_RELAY" || cfg.NATSSubject != "forms.deliver" {
		t.Fatalf("NATS defaults = %q %q %q; NATS must be off unless asked for", cfg.NATSURL, cfg.NATSStream, cfg.NATSSubject)
	}

	t.Setenv("FORMS_FRAGMENT_SITES", "nosuch")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("a fragment site that cannot submit was accepted")
	}
	t.Setenv("FORMS_FRAGMENT_SITES", "")
	t.Setenv("FORMS_NATS_SUBJECT", "forms.>")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("a wildcard subject was accepted")
	}
}
