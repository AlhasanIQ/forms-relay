package forms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AlhasanIQ/forms-relay/internal/buildinfo"
)

// Destination delivers a submission somewhere. Deliver is called at least once
// per delivery and again after every failure, so it must be safe to repeat.
//
// A returned error is retried with backoff unless it is a *DeliveryError
// marked Permanent.
type Destination interface {
	Deliver(ctx context.Context, d Delivery) error
}

// DeliveryError is a failed delivery with instructions for the dispatcher.
type DeliveryError struct {
	Err error
	// Permanent means retrying cannot help: the destination rejected the
	// request itself (a revoked token, an unknown chat).
	Permanent bool
	// RetryAfter is how long the destination asked every sender to wait.
	RetryAfter time.Duration
}

func (e *DeliveryError) Error() string { return e.Err.Error() }
func (e *DeliveryError) Unwrap() error { return e.Err }

var errInvalidURL = errors.New("invalid destination URL")

// newDestination builds the sender for a validated destination config.
func newDestination(cfg DestinationConfig) (Destination, error) {
	// Attempts are bounded by the dispatcher's context. Redirects are not
	// followed: a 301 would turn the POST into a GET and a 200 from wherever
	// it led would be recorded as a delivery, and a 307 would re-send the
	// payload to a host nobody configured. A 3xx is a failed delivery.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	switch cfg.Type {
	case "telegram":
		return &telegram{token: cfg.token, chatID: cfg.ChatID, threadID: cfg.ThreadID, client: client, base: "https://api.telegram.org"}, nil
	case "discord":
		return &discord{token: cfg.token, channelID: cfg.ChannelID, url: cfg.url, threadID: cfg.ThreadID, client: client, base: "https://discord.com"}, nil
	case "webhook":
		return &webhook{url: cfg.url, secret: []byte(cfg.secret), client: client}, nil
	}
	return nil, fmt.Errorf("unknown destination type %q", cfg.Type)
}

// postJSON sends body and classifies the response: 2xx is success, 408, 429
// and 5xx are retryable, and any other status (3xx included) is permanent. The response body
// is returned for the caller to read API-specific detail from.
//
// The request URL never appears in a returned error, because for Telegram and
// Discord the URL is the credential.
func postJSON(ctx context.Context, client *http.Client, target string, header http.Header, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, &DeliveryError{Err: errInvalidURL, Permanent: true}
	}
	req.Header = header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "forms-relay/"+buildinfo.Commit)

	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	switch {
	case resp.StatusCode < 300:
		return reply, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		wait, _ := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
		return reply, &DeliveryError{
			Err:        errors.New("rate limited (429)"),
			RetryAfter: time.Duration(wait * float64(time.Second)),
		}
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		return reply, fmt.Errorf("destination returned %d", resp.StatusCode)
	default:
		return reply, &DeliveryError{Err: fmt.Errorf("destination returned %d", resp.StatusCode), Permanent: true}
	}
}

// submissionData is the JSON a machine destination receives: the data of the
// CloudEvent. Field names are a public contract; see docs/events.md.
type submissionData struct {
	ID         string    `json:"id"`
	ReceivedAt time.Time `json:"received_at"`
	Site       string    `json:"site"`
	Topic      string    `json:"topic"`
	Name       string    `json:"name"`
	Email      string    `json:"email"`
	Phone      string    `json:"phone,omitempty"`
	Company    string    `json:"company,omitempty"`
	Message    string    `json:"message,omitempty"`
	// Fields holds every field of the site's form by name, sent or not. The
	// five above repeat the fields of those names, for a form that has them.
	Fields map[string]string `json:"fields"`
	Client clientData        `json:"client"`
	Spam   spamData          `json:"spam"`
}

type clientData struct {
	IP        string `json:"ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	Origin    string `json:"origin,omitempty"`
	Referer   string `json:"referer,omitempty"`
}

type spamData struct {
	Score   int      `json:"score"`
	Signals []string `json:"signals"`
}

// CloudEvents 1.0 attributes of a submission event.
const (
	ceSpecVersion = "1.0"
	ceType        = "com.github.alhasaniq.forms-relay.submission"
)

// ceSource identifies the form a submission came through.
func ceSource(sub Submission) string { return "forms-relay/" + sub.Site }

func newSubmissionData(sub Submission) submissionData {
	signals := sub.SpamSignals
	if signals == nil {
		signals = []string{}
	}
	fields := make(map[string]string, len(sub.Fields))
	for _, f := range sub.Fields {
		fields[f.Name] = f.Value
	}
	return submissionData{
		ID: sub.EventID, ReceivedAt: sub.CreatedAt.UTC(),
		Site: sub.Site, Topic: sub.Topic,
		Name: fields["name"], Email: fields["email"], Phone: fields["phone"],
		Company: fields["company"], Message: fields["message"],
		Fields: fields,
		Client: clientData{IP: sub.IP, UserAgent: sub.UserAgent, Origin: sub.Origin, Referer: sub.Referer},
		Spam:   spamData{Score: sub.SpamScore, Signals: signals},
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only for values built from our own types
	}
	return b
}

func clip(v string, max int) string {
	r := []rune(v)
	if len(r) <= max {
		return v
	}
	return string(r[:max-1]) + "…"
}

func orText(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// topicLabel names a submission for people. Topics are free-form and set by
// the site's form: "investor-deck-request" reads "Investor deck request".
func topicLabel(topic, fallback string) string {
	if topic == "" || topic == defaultTopic {
		return fallback
	}
	words := strings.FieldsFunc(topic, func(r rune) bool { return r == '-' || r == '_' })
	if len(words) == 0 {
		return fallback
	}
	label := []rune(strings.Join(words, " "))
	label[0] = unicode.ToUpper(label[0])
	return string(label)
}

func spamLine(sub Submission) string {
	if len(sub.SpamSignals) == 0 {
		return fmt.Sprintf("%d", sub.SpamScore)
	}
	return fmt.Sprintf("%d (%s)", sub.SpamScore, strings.Join(sub.SpamSignals, ", "))
}
