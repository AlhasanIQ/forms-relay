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

// formatText renders a submission as plain text for a chat: the form's
// fields in order, with the message field last among them.
func formatText(m Submission) string {
	return fit(telegramLimit, m, func(fieldLen, messageRoom int) string {
		lines := []string{
			"\U0001F4AC " + clip(topicLabel(m.Topic, "Contact message"), 80),
			"Site: " + m.Site,
		}
		var message *Field
		for i, f := range m.Fields {
			if f.Role == RoleMessage {
				message = &m.Fields[i]
				continue
			}
			lines = append(lines, clip(f.Label, maxLabel)+": "+clip(orText(f.Value, "n/a"), fieldLen))
		}
		lines = append(lines, "Topic: "+clip(m.Topic, maxTopicLength))
		if message != nil {
			text := clipUnits(orText(message.Value, "(no message)"), messageRoom)
			lines = append(lines, clip(message.Label, maxLabel)+": "+text)
		}
		lines = append(lines, "IP: "+clip(orText(m.IP, "n/a"), 80))
		if m.SpamScore > 0 {
			lines = append(lines, "Spam score: "+spamLine(m))
		}
		return strings.Join(lines, "\n")
	})
}

// A chat rejects a message over its length limit, and that rejection is
// permanent: the text would be just as long on a requeue. So a submission is
// always made to fit. The widths below are what a field is shown at when
// there is room, which there is for any ordinary form.
const (
	maxLabel       = 40  // characters of a field's label
	maxFieldShown  = 160 // characters of a field other than the message
	minMessageRoom = 200 // UTF-16 units kept for the message while fields are narrowed
)

// fit renders a submission within limit UTF-16 units. build lays the message
// out with every field but the message cut to fieldLen characters and the
// message to messageRoom units. Fields are narrowed, by halves, only when a
// form has so many long values that the message would otherwise be squeezed
// out.
func fit(limit int, m Submission, build func(fieldLen, messageRoom int) string) string {
	reserve := 0
	if m.role(RoleMessage) != "" {
		reserve = minMessageRoom
	}
	fieldLen := maxFieldShown
	for ; fieldLen > 8; fieldLen /= 2 {
		if units(build(fieldLen, 0))+reserve <= limit {
			break
		}
	}
	// build(n, 0) holds a one-unit ellipsis where the message goes.
	room := limit - units(build(fieldLen, 0)) + 1
	return clipUnits(build(fieldLen, max(room, 1)), limit)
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
		"Latest: " + clip(orText(m.role(RoleEmail), "n/a"), 160),
		"IP: " + clip(orText(m.IP, "n/a"), 80),
		"",
		"Every one of them is stored. Further messages are coalesced until the",
		"burst stops; review them in the submissions table.",
	}, "\n")
}
