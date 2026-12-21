package forms

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var sample = Delivery{
	Kind: KindSubmission,
	Submission: Submission{
		EventID: "0197a0c1-0000-7000-8000-000000000001", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Site: "example", Topic: "investor-deck-request",
		Fields: contact("name", "Ada Lovelace", "email", "ada_l@example.com",
			"message", "Hi @everyone, see [my site](https://evil.example) *now*"),
		IP: "203.0.113.9", UserAgent: "Mozilla/5.0", Origin: "https://example.com",
		SpamScore: 25, SpamSignals: []string{SignalLink},
	},
}

// capture is an HTTP endpoint that records one request and answers as told.
type capture struct {
	*httptest.Server
	status int
	header http.Header
	reply  string

	path   string
	query  string
	got    http.Header
	body   []byte
	fields map[string]any
}

func newCapture(t *testing.T) *capture {
	t.Helper()
	c := &capture{status: http.StatusOK}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.path, c.query, c.got = r.URL.Path, r.URL.RawQuery, r.Header
		c.body, _ = io.ReadAll(r.Body)
		c.fields = nil
		_ = json.Unmarshal(c.body, &c.fields)
		for k, v := range c.header {
			w.Header()[k] = v
		}
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.reply)
	}))
	t.Cleanup(c.Close)
	return c
}

func deliveryError(t *testing.T, err error) *DeliveryError {
	t.Helper()
	var de *DeliveryError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v (%T), want a *DeliveryError", err, err)
	}
	return de
}

func TestTelegramSendsPlainText(t *testing.T) {
	api := newCapture(t)
	tg := &telegram{token: "123:secret", chatID: "-100", threadID: "7", client: api.Client(), base: api.URL}
	if err := tg.Deliver(context.Background(), sample); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if api.path != "/bot123:secret/sendMessage" {
		t.Fatalf("path = %s", api.path)
	}
	if _, formatted := api.fields["parse_mode"]; formatted {
		t.Fatal("parse_mode set: visitor text would be interpreted as markup")
	}
	if api.fields["chat_id"] != "-100" || api.fields["message_thread_id"] != float64(7) {
		t.Fatalf("addressing = %v / %v", api.fields["chat_id"], api.fields["message_thread_id"])
	}
	text, _ := api.fields["text"].(string)
	for _, want := range []string{"Investor deck request\n", "Name: Ada Lovelace", "Email: ada_l@example.com", "Topic: investor-deck-request", "IP: 203.0.113.9", "Spam score: 25 (link)"} {
		if !strings.Contains(text, want) {
			t.Errorf("text missing %q:\n%s", want, text)
		}
	}
}

func TestTelegramClassifiesFailures(t *testing.T) {
	api := newCapture(t)
	tg := &telegram{token: "123:secret", chatID: "-100", client: api.Client(), base: api.URL}

	api.status, api.reply = http.StatusTooManyRequests, `{"ok":false,"description":"Too Many Requests: retry after 31","parameters":{"retry_after":31}}`
	if de := deliveryError(t, tg.Deliver(context.Background(), sample)); de.Permanent || de.RetryAfter != 31*time.Second {
		t.Fatalf("flood wait: %+v, want a 31s retry", de)
	}

	api.status, api.reply = http.StatusBadRequest, `{"ok":false,"description":"Bad Request: chat not found"}`
	de := deliveryError(t, tg.Deliver(context.Background(), sample))
	if !de.Permanent || !strings.Contains(de.Error(), "chat not found") {
		t.Fatalf("bad request: %+v, want permanent with Telegram's reason", de)
	}

	api.status, api.reply = http.StatusBadGateway, ""
	var perm *DeliveryError
	if err := tg.Deliver(context.Background(), sample); err == nil || errors.As(err, &perm) && perm.Permanent {
		t.Fatalf("502: err = %v, want a retryable error", err)
	}
}

// The bot token is part of the Telegram URL and the webhook token part of the
// Discord one. An error is logged and stored, so it must never carry the URL.
func TestTransportErrorsDoNotLeakCredentialURLs(t *testing.T) {
	api := newCapture(t)
	base := api.URL
	api.Close() // connection refused from here on

	tg := &telegram{token: "123:secret-token", chatID: "1", client: http.DefaultClient, base: base}
	dc := &discord{url: base + "/api/webhooks/1/secret-token", client: http.DefaultClient}
	bot := &discord{token: "secret-token", channelID: "123456789012345678", client: http.DefaultClient, base: base}
	for name, dest := range map[string]Destination{"telegram": tg, "discord webhook": dc, "discord bot": bot} {
		err := dest.Deliver(context.Background(), sample)
		if err == nil {
			t.Fatalf("%s: delivered to a closed server", name)
		}
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("%s: error leaks the credential: %v", name, err)
		}
	}
}

// Telegram rejects text over 4096 UTF-16 units, permanently. The longest
// message intake accepts, written in emoji (two units each), must be shortened
// to fit rather than lost.
func TestTelegramTextFitsLimitAtWorstCase(t *testing.T) {
	wide := func(n int) string { return strings.Repeat("\U0001F600", n) }
	text := formatText(Submission{
		Site: "example", Topic: wide(80),
		Fields: contact("name", wide(160), "email", wide(320), "phone", wide(30), "company", wide(200), "message", wide(2000)),
		IP:     wide(80), SpamScore: 100,
		SpamSignals: []string{SignalLink, SignalManyLinks, SignalMarkup, SignalURLInName, SignalNoOrigin, SignalNoUserAgent, SignalScriptedClient, SignalBurst},
	})
	if n := units(text); n > telegramLimit {
		t.Fatalf("text is %d UTF-16 units, limit %d", n, telegramLimit)
	}
	if !utf8.ValidString(text) || !strings.Contains(text, "\nSpam score: 100") {
		t.Fatalf("shortening broke the text or dropped the trailing lines:\n%s", text)
	}
	if short := formatText(Submission{Fields: contact("message", "hello")}); !strings.Contains(short, "Message: hello\n") {
		t.Fatalf("a short message was altered:\n%s", short)
	}
}

// A redirect must be a failed delivery. Followed, a 301 turns the POST into a
// GET, and a 200 from wherever it leads would be recorded as delivered.
func TestRedirectIsNotADelivery(t *testing.T) {
	landed := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { landed = true }))
	defer elsewhere.Close()
	moved := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusMovedPermanently))
	defer moved.Close()

	dest, err := newDestination(DestinationConfig{Type: "webhook", url: moved.URL})
	if err != nil {
		t.Fatalf("newDestination: %v", err)
	}
	if de := deliveryError(t, dest.Deliver(context.Background(), sample)); !de.Permanent {
		t.Fatalf("301: %+v, want a permanent failure", de)
	}
	if landed {
		t.Fatal("the redirect was followed")
	}
}

func discordContent(t *testing.T, api *capture) string {
	t.Helper()
	if !strings.Contains(string(api.body), `"allowed_mentions":{"parse":[]}`) {
		t.Fatalf("mentions are not disabled: %s", api.body)
	}
	if api.fields["flags"] != float64(suppressEmbeds) {
		t.Fatalf("flags = %v, want link previews suppressed", api.fields["flags"])
	}
	content, _ := api.fields["content"].(string)
	return content
}

// A Discord channel is shared with other people. What a visitor typed must
// arrive inert, and the visitor's address must not arrive at all.
func TestDiscordBotPostsInertMessageWithoutNetworkMetadata(t *testing.T) {
	api := newCapture(t)
	bot := &discord{token: "bot-token", channelID: "123456789012345678", client: api.Client(), base: api.URL}
	if err := bot.Deliver(context.Background(), sample); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if api.path != "/api/v10/channels/123456789012345678/messages" || api.got.Get("Authorization") != "Bot bot-token" {
		t.Fatalf("request went to %s with Authorization %q", api.path, api.got.Get("Authorization"))
	}
	want := "New enquiry · example\n>>> Name: Ada Lovelace\nEmail: ada\\_l@example.com\n" +
		"Topic: investor-deck-request\nSpam score: 25 \\(link\\)\n" +
		`Message: Hi @everyone, see \[my site\]\(https://evil.example\) \*now\*`
	if got := discordContent(t, api); got != want {
		t.Fatalf("content =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(string(api.body), sample.Submission.IP) {
		t.Fatalf("the visitor's address was posted to the channel: %s", api.body)
	}
}

func TestDiscordWebhookPostsToThread(t *testing.T) {
	api := newCapture(t)
	hook := &discord{url: api.URL + "/api/webhooks/1/token", threadID: "123456789012345678", client: api.Client()}
	if err := hook.Deliver(context.Background(), sample); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if api.path != "/api/webhooks/1/token" || api.query != "thread_id=123456789012345678&wait=true" {
		t.Fatalf("request = %s?%s, want the webhook with thread_id and wait=true", api.path, api.query)
	}
	if api.got.Get("Authorization") != "" || !strings.HasPrefix(discordContent(t, api), "New enquiry · example\n>>> ") {
		t.Fatalf("webhook request: Authorization %q, body %s", api.got.Get("Authorization"), api.body)
	}
}

// Discord rejects content over 2000 UTF-16 units. A long message is shortened
// to fit; a newline in it cannot end the quote block's line early.
func TestDiscordMessageFitsLimitAndStaysOneBlock(t *testing.T) {
	api := newCapture(t)
	bot := &discord{token: "t", channelID: "123456789012345678", client: api.Client(), base: api.URL}
	long := sample
	long.Submission.Fields = contact("name", "Ada Lovelace", "message", "first\nsecond "+strings.Repeat("\U0001F30D", 2000))
	if err := bot.Deliver(context.Background(), long); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	content := discordContent(t, api)
	if n := units(content); n > discordLimit || !strings.HasSuffix(content, "…") {
		t.Fatalf("content is %d UTF-16 units (limit %d), ends %q", n, discordLimit, content[len(content)-8:])
	}
	if !strings.Contains(content, "Message: first second ") {
		t.Fatalf("message was not folded to one line:\n%.200s", content)
	}

	notice := sample
	notice.Kind = KindBurstNotice
	if err := bot.Deliver(context.Background(), notice); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got := discordContent(t, api); got != "Several enquiries arrived together for example. Review the saved submissions." {
		t.Fatalf("digest = %q", got)
	}
}

func TestDiscordHonoursRetryAfter(t *testing.T) {
	api := newCapture(t)
	api.status, api.header = http.StatusTooManyRequests, http.Header{"Retry-After": {"2.5"}}
	bot := &discord{token: "t", channelID: "123456789012345678", client: api.Client(), base: api.URL}
	if de := deliveryError(t, bot.Deliver(context.Background(), sample)); de.Permanent || de.RetryAfter != 2500*time.Millisecond {
		t.Fatalf("429: %+v, want a 2.5s retry", de)
	}
	api.status = http.StatusForbidden // the bot lost access to the channel
	if de := deliveryError(t, bot.Deliver(context.Background(), sample)); !de.Permanent {
		t.Fatalf("403: %+v, want permanent", de)
	}
}

func TestWebhookSendsSignedCloudEvent(t *testing.T) {
	api := newCapture(t)
	wh := &webhook{url: api.URL + "/forms", secret: []byte("k"), client: api.Client()}
	if err := wh.Deliver(context.Background(), sample); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got := api.got.Get("Content-Type"); got != "application/cloudevents+json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got, want := api.got.Get("X-Forms-Relay-Signature-256"), "sha256="+sign([]byte("k"), api.body); got != want {
		t.Fatalf("signature = %q, want the HMAC of the exact body %q", got, want)
	}
	if api.got.Get("X-Forms-Relay-Event") != sample.Submission.EventID {
		t.Fatal("event id header missing")
	}

	var ev struct {
		SpecVersion, ID, Source, Type, Time string
		Data                                struct {
			ID, Site, Topic, Name, Email, Message string
			ReceivedAt                            string `json:"received_at"`
			Client                                struct {
				IP        string
				UserAgent string `json:"user_agent"`
			}
			Spam struct {
				Score   int
				Signals []string
			}
		}
	}
	if err := json.Unmarshal(api.body, &ev); err != nil {
		t.Fatalf("body: %v", err)
	}
	if ev.SpecVersion != "1.0" || ev.ID != sample.Submission.EventID || ev.Source != "forms-relay/example" ||
		ev.Type != "com.github.alhasaniq.forms-relay.submission" || ev.Time != "2026-01-02T03:04:05Z" {
		t.Fatalf("envelope = %+v", ev)
	}
	d := ev.Data
	if d.ID != ev.ID || d.Site != "example" || d.Email != "ada_l@example.com" || d.ReceivedAt != ev.Time ||
		d.Client.IP != "203.0.113.9" || d.Client.UserAgent != "Mozilla/5.0" || d.Spam.Score != 25 || len(d.Spam.Signals) != 1 {
		t.Fatalf("data = %+v", d)
	}

	// Unsigned when no secret is configured, and signals is [] rather than null.
	clean := sample
	clean.Submission.SpamSignals, clean.Submission.SpamScore = nil, 0
	wh.secret = nil
	if err := wh.Deliver(context.Background(), clean); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if api.got.Get("X-Forms-Relay-Signature-256") != "" || !strings.Contains(string(api.body), `"signals":[]`) {
		t.Fatalf("unsigned delivery: header %q body %s", api.got.Get("X-Forms-Relay-Signature-256"), api.body)
	}
}

func TestTopicLabel(t *testing.T) {
	for topic, want := range map[string]string{
		"": "Contact message", "contact": "Contact message",
		"investor-deck-request": "Investor deck request", "press_enquiry": "Press enquiry", "--": "Contact message",
		"émission-radio": "Émission radio",
	} {
		if got := topicLabel(topic, "Contact message"); got != want {
			t.Errorf("topicLabel(%q) = %q, want %q", topic, got, want)
		}
	}
}
