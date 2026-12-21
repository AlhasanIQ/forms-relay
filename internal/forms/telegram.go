package forms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"
)

// telegram posts to a chat through the Telegram Bot API.
type telegram struct {
	token    string
	chatID   string
	threadID string
	client   *http.Client
	base     string
}

func (t *telegram) Deliver(ctx context.Context, d Delivery) error {
	text := formatText(d.Submission)
	if d.Kind == KindBurstNotice {
		text = formatBurstText(d.Submission)
	}
	// Plain text, no parse_mode: nothing a visitor types is interpreted.
	msg := map[string]any{
		"chat_id":              t.chatID,
		"text":                 text,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if t.threadID != "" {
		msg["message_thread_id"] = json.Number(t.threadID)
	}
	reply, err := postJSON(ctx, t.client, t.base+"/bot"+t.token+"/sendMessage", nil, mustJSON(msg))
	if err == nil {
		return nil
	}
	// Telegram explains itself in the body, and puts the flood-wait there
	// rather than in a Retry-After header.
	var api struct {
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	var de *DeliveryError
	if json.Unmarshal(reply, &api) == nil && errors.As(err, &de) {
		if api.Description != "" {
			de.Err = fmt.Errorf("%w: %s", de.Err, clip(api.Description, 200))
		}
		if api.Parameters.RetryAfter > 0 {
			de.RetryAfter = time.Duration(api.Parameters.RetryAfter) * time.Second
		}
	}
	return err
}

// telegramLimit is the longest text sendMessage accepts. Telegram counts
// UTF-16 code units, so an emoji is two.
const telegramLimit = 4096

// formatText renders a submission as plain text for a chat. The message is
// given whatever room the other lines leave, so a long one is shortened rather
// than rejected by Telegram -- a rejection is permanent, and the text would be
// just as long on a requeue.
func formatText(m Submission) string {
	head := []string{
		"\U0001F4AC " + clip(topicLabel(m.Topic, "Contact message"), 80),
		"Site: " + m.Site,
		"Name: " + clip(m.Name, 120),
		"Email: " + clip(m.Email, 160),
		"Phone: " + clip(orText(m.Phone, "n/a"), 30),
		"Company: " + clip(orText(m.Company, "n/a"), 120),
		"Topic: " + clip(m.Topic, 80),
	}
	tail := []string{"IP: " + clip(orText(m.IP, "n/a"), 80)}
	if m.SpamScore > 0 {
		tail = append(tail, "Spam score: "+spamLine(m))
	}
	const label = "Message: "
	used := units(strings.Join(head, "\n")) + units(strings.Join(tail, "\n")) + units(label) + 2
	message := clipUnits(clip(orText(m.Message, "(no message)"), 1000), telegramLimit-used)
	return strings.Join(append(append(head, label+message), tail...), "\n")
}

// units is the length of v in UTF-16 code units.
func units(v string) int {
	n := 0
	for _, r := range v {
		n += utf16.RuneLen(r)
	}
	return n
}

// clipUnits shortens v to at most max UTF-16 code units, on a rune boundary.
func clipUnits(v string, max int) string {
	if units(v) <= max {
		return v
	}
	n := 1 // the ellipsis
	for i, r := range v {
		if n += utf16.RuneLen(r); n > max {
			return v[:i] + "…"
		}
	}
	return v
}

// formatBurstText replaces the per-message notification while submissions
// arrive faster than the chat is shown them. It says where to look, so a
// genuine rush -- a conference booth on one NAT address -- is surfaced rather
// than collapsed into nothing.
func formatBurstText(m Submission) string {
	return strings.Join([]string{
		"\U0001F4E5 Submission burst",
		"Submissions are arriving faster than they are shown here one by one.",
		"Site: " + m.Site,
		"Latest: " + clip(orText(m.Email, "n/a"), 160),
		"IP: " + clip(orText(m.IP, "n/a"), 80),
		"",
		"Every one of them is stored. Further messages are coalesced until the",
		"burst stops; review them in the submissions table.",
	}, "\n")
}
