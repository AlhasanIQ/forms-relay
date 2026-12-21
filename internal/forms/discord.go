package forms

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// discord posts a message to one Discord channel, either as a bot (token and
// channel ID) or through a channel webhook (URL). Nothing a visitor types can
// change the destination, ping a member, render as markup, or unfurl a link.
type discord struct {
	token, channelID string // bot
	url, threadID    string // webhook
	client           *http.Client
	base             string
}

// discordLimit is the longest message content Discord accepts, in UTF-16 code
// units.
const discordLimit = 2000

// suppressEmbeds is the message flag that stops Discord from unfurling links.
const suppressEmbeds = 1 << 2

func (c *discord) Deliver(ctx context.Context, d Delivery) error {
	text := discordMessage(d.Submission)
	if d.Kind == KindBurstNotice {
		text = "Several enquiries arrived together for " + d.Submission.Site + ". Review the saved submissions."
	}
	body := mustJSON(map[string]any{
		"content":          clipUnits(text, discordLimit),
		"allowed_mentions": map[string]any{"parse": []string{}},
		"flags":            suppressEmbeds,
	})

	if c.url == "" {
		header := http.Header{"Authorization": {"Bot " + c.token}}
		_, err := postJSON(ctx, c.client, c.base+"/api/v10/channels/"+c.channelID+"/messages", header, body)
		return err
	}
	target, err := url.Parse(c.url)
	if err != nil {
		return &DeliveryError{Err: errInvalidURL, Permanent: true}
	}
	q := target.Query()
	// wait=true makes Discord answer only once the message exists, so a 2xx
	// means delivered rather than queued.
	q.Set("wait", "true")
	if c.threadID != "" {
		q.Set("thread_id", c.threadID)
	}
	target.RawQuery = q.Encode()
	_, err = postJSON(ctx, c.client, target.String(), nil, body)
	return err
}

// discordMessage renders a submission as a quoted block: the fields that were
// filled in, in the form's order. A channel is shared with other people, so
// network metadata (the visitor's address) is left out; it stays in the
// database.
func discordMessage(m Submission) string {
	return fit(discordLimit, m, func(fieldLen, messageRoom int) string {
		var lines []string
		add := func(label, value string) {
			if value != "" {
				lines = append(lines, discordField(clip(label, maxLabel))+": "+value)
			}
		}
		var message *Field
		for i, f := range m.Fields {
			if f.Role == RoleMessage {
				message = &m.Fields[i]
				continue
			}
			add(f.Label, discordField(clip(f.Value, fieldLen)))
		}
		if m.Topic != defaultTopic {
			add("Topic", discordField(m.Topic))
		}
		if m.SpamScore > 0 {
			add("Spam score", discordField(spamLine(m)))
		}
		// The message goes last: it is the part that can be long, so it is
		// the part that is shortened.
		if message != nil {
			add(message.Label, clipUnits(discordField(message.Value), messageRoom))
		}
		return "New enquiry · " + m.Site + "\n>>> " + strings.Join(lines, "\n")
	})
}

// discordField makes visitor text inert: one line, with every character
// Discord would read as markdown escaped, so it is shown as typed and cannot
// render a masked link like [your bank](https://evil).
func discordField(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	var out strings.Builder
	for _, r := range value {
		if strings.ContainsRune("[]()<>*_~|`#\\", r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}
