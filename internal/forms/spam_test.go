package forms

import (
	"slices"
	"testing"
)

func TestScoreSpam(t *testing.T) {
	browser := Submission{
		Fields: contact("name", "Ada Lovelace", "message", "Hello, I would like to talk about your work."),
		Origin: "https://example.com", UserAgent: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0",
	}
	with := func(edit func(*Submission)) Submission {
		sub := browser
		edit(&sub)
		return sub
	}
	cases := []struct {
		name    string
		sub     Submission
		burst   bool
		score   int
		signals []string
	}{
		{"ordinary browser submission", browser, false, 0, nil},
		{"one link is unusual, not damning", with(func(s *Submission) { set(s, "message", "See https://example.org/page") }), false, 25, []string{SignalLink}},
		{"www counts as a link", with(func(s *Submission) { set(s, "message", "visit www.example.org today") }), false, 25, []string{SignalLink}},
		{"link farm", with(func(s *Submission) { set(s, "message", "http://a.example http://b.example http://c.example") }), false, 50, []string{SignalLink, SignalManyLinks}},
		{"html anchor", with(func(s *Submission) { set(s, "message", `<a href="https://x.example">win</a>`) }), false, 55, []string{SignalLink, SignalMarkup}},
		{"bbcode", with(func(s *Submission) { set(s, "message", "[url=x.example]win[/url]") }), false, 30, []string{SignalMarkup}},
		{"url as a name", with(func(s *Submission) { set(s, "name", "https://x.example") }), false, 40, []string{SignalURLInName}},
		{"posted without Origin", with(func(s *Submission) { s.Origin = "" }), false, 40, []string{SignalNoOrigin}},
		{"no user agent", with(func(s *Submission) { s.UserAgent = "" }), false, 30, []string{SignalNoUserAgent}},
		{"http library", with(func(s *Submission) { s.UserAgent = "python-requests/2.32" }), false, 30, []string{SignalScriptedClient}},
		{"burst alone", browser, true, 20, []string{SignalBurst}},
		{"everything at once is capped", with(func(s *Submission) {
			s.Origin, s.UserAgent = "", "curl/8.5"
			set(s, "name", "www.x.example")
			set(s, "message", `<a href="http://a.example">a</a> http://b.example http://c.example`)
		}), true, 100, []string{SignalLink, SignalManyLinks, SignalMarkup, SignalURLInName, SignalNoOrigin, SignalScriptedClient, SignalBurst}},
	}
	for _, tc := range cases {
		score, signals := scoreSpam(tc.sub, tc.burst)
		if score != tc.score || !slices.Equal(signals, tc.signals) {
			t.Errorf("%s: got %d %v, want %d %v", tc.name, score, signals, tc.score, tc.signals)
		}
	}
}

// Every signal a route may name has a weight, and the other way round.
func TestSpamSignalsAllHaveWeights(t *testing.T) {
	all := []string{SignalLink, SignalManyLinks, SignalMarkup, SignalURLInName, SignalNoOrigin, SignalNoUserAgent, SignalScriptedClient, SignalBurst}
	if len(all) != len(spamWeights) {
		t.Fatalf("%d signals, %d weights", len(all), len(spamWeights))
	}
	for _, s := range all {
		if spamWeights[s] <= 0 {
			t.Errorf("signal %q has no weight", s)
		}
	}
}
