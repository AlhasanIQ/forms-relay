package forms

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"
)

// webhook POSTs each submission as a structured-mode CloudEvent. It is the
// integration point for anything that should act on a submission rather than
// read it: a triage agent, a classifier, a CRM.
type webhook struct {
	url    string
	secret []byte
	client *http.Client
}

type cloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Time            time.Time       `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

func (w *webhook) Deliver(ctx context.Context, d Delivery) error {
	sub := d.Submission
	body := mustJSON(cloudEvent{
		SpecVersion: ceSpecVersion, ID: sub.EventID, Source: ceSource(sub), Type: ceType,
		Time: sub.CreatedAt.UTC(), DataContentType: "application/json",
		Data: mustJSON(newSubmissionData(sub)),
	})
	header := http.Header{}
	header.Set("Content-Type", "application/cloudevents+json")
	header.Set("X-Forms-Relay-Event", sub.EventID)
	if len(w.secret) > 0 {
		header.Set("X-Forms-Relay-Signature-256", "sha256="+sign(w.secret, body))
	}
	_, err := postJSON(ctx, w.client, w.url, header, body)
	return err
}

// sign returns the hex HMAC-SHA256 of body, the same scheme GitHub webhooks
// use, so receivers can reuse an existing verifier.
func sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
