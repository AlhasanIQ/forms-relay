package forms

import (
	"regexp"
	"strings"
)

// A spam signal is one observable reason to doubt a submission. Signals are
// deliberately few and explainable: the score exists so a route can send a
// doubtful message somewhere other than the main inbox, never to reject it.
// The weights are documented in the README; change both together.
const (
	SignalLink           = "link"            // the message field contains a URL
	SignalManyLinks      = "many_links"      // the message field contains three or more URLs
	SignalMarkup         = "markup"          // HTML or BBCode link markup in the message field
	SignalURLInName      = "url_in_name"     // a URL in the name field
	SignalNoOrigin       = "no_origin"       // accepted without an Origin header
	SignalNoUserAgent    = "no_user_agent"   // no User-Agent header
	SignalScriptedClient = "scripted_client" // User-Agent of an HTTP library or CLI
	SignalBurst          = "burst"           // sender's address is over the burst limit
)

var spamWeights = map[string]int{
	SignalLink:           25,
	SignalManyLinks:      25,
	SignalMarkup:         30,
	SignalURLInName:      40,
	SignalNoOrigin:       40,
	SignalNoUserAgent:    30,
	SignalScriptedClient: 30,
	SignalBurst:          20,
}

var (
	urlPattern      = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s<>"']+`)
	markupPattern   = regexp.MustCompile(`(?i)<a\s[^>]*href|\[(?:url|link)[=\]]`)
	scriptedPattern = regexp.MustCompile(`(?i)\b(?:curl|wget|python|go-http-client|okhttp|java|libwww|httpie|axios|node|undici|scrapy|aiohttp|httpx|guzzle|postman|headless)`)
)

// scoreSpam returns a 0-100 score and the signals that produced it, in a fixed
// order. burst reports whether the sender's address is over the burst limit.
func scoreSpam(sub Submission, burst bool) (int, []string) {
	var signals []string
	add := func(ok bool, signal string) {
		if ok {
			signals = append(signals, signal)
		}
	}

	message := sub.role(RoleMessage)
	links := len(urlPattern.FindAllStringIndex(message, 3))
	add(links >= 1, SignalLink)
	add(links >= 3, SignalManyLinks)
	add(markupPattern.MatchString(message), SignalMarkup)
	add(urlPattern.MatchString(sub.role(RoleName)), SignalURLInName)
	add(strings.TrimSpace(sub.Origin) == "", SignalNoOrigin)
	add(sub.UserAgent == "", SignalNoUserAgent)
	add(scriptedPattern.MatchString(sub.UserAgent), SignalScriptedClient)
	add(burst, SignalBurst)

	score := 0
	for _, s := range signals {
		score += spamWeights[s]
	}
	return min(score, 100), signals
}
