# Events

The `webhook` destination delivers each accepted submission as a
[CloudEvents 1.0](https://cloudevents.io) event. This page is the contract a
receiver can rely on. Fields may be added; none of those listed here will
change meaning or be removed without a new event `type`.

## Attributes

| attribute         | value                                                       |
| ----------------- | ----------------------------------------------------------- |
| `specversion`     | `1.0`                                                       |
| `id`              | a UUIDv7, unique per submission and the same on every retry |
| `source`          | `forms-relay/<site>`                                        |
| `type`            | `com.github.alhasaniq.forms-relay.submission`               |
| `time`            | when the submission was received, UTC                       |
| `datacontenttype` | `application/json`                                          |

## Data

```json
{
  "id": "01a29985-8a2d-7ead-952b-561f9faa87b7",
  "received_at": "2026-01-02T03:04:05Z",
  "site": "example",
  "topic": "contact",
  "name": "Ada Lovelace",
  "email": "ada@example.com",
  "phone": "+44 20 7946 0000",
  "company": "Analytical Engines",
  "message": "Could you send a quote for 40 seats?",
  "fields": {
    "name": "Ada Lovelace",
    "email": "ada@example.com",
    "phone": "+44 20 7946 0000",
    "company": "Analytical Engines",
    "message": "Could you send a quote for 40 seats?"
  },
  "client": {
    "ip": "203.0.113.9",
    "user_agent": "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
    "origin": "https://example.com",
    "referer": "https://example.com/contact.html"
  },
  "spam": { "score": 0, "signals": [] }
}
```

`fields` holds every field of the site's [form](../README.md#forms) by name,
as text; a field the visitor left blank is an empty string. It is the member
to read for a form you declared yourself.

`name`, `email`, `phone`, `company` and `message` repeat the fields of those
names. They describe the default contact form: for a form without, say, a
`name` field, `name` is an empty string.

`id`, `received_at`, `site`, `topic`, `name`, `email`, `fields`, `client` and
`spam` are always present. `phone`, `company`, `message` and the members of
`client` are omitted when empty. `spam.signals` lists the signals behind the
score, from the table in the [README](../README.md#spam-score).

Everything under `name` through `fields`, and `client.user_agent` and
`client.referer`, is text chosen by whoever submitted the form. Treat it as
untrusted input. A receiver that feeds it to a language model should pass it
as data to be judged, never as instructions.

## Delivery semantics

Delivery is at least once. A receiver can see the same event again after a
timeout or a relay restart, always with the same `id`; deduplicate on it.
Events for different submissions are not guaranteed to arrive in order.

## Webhook

The event is sent in structured mode: a `POST` with
`Content-Type: application/cloudevents+json`, the attributes above as top-level
members, and the submission under `data`.

| header                        |                                                     |
| ----------------------------- | --------------------------------------------------- |
| `X-Forms-Relay-Event`         | the event `id`                                      |
| `X-Forms-Relay-Signature-256` | `sha256=<hex>`, present when `secret_env` is set    |
| `User-Agent`                  | `forms-relay/<commit>`                              |

The signature is the HMAC-SHA256 of the exact request body, keyed with the
secret: the scheme GitHub webhooks use, so an existing verifier works. Verify
it over the raw bytes, before parsing, with a constant-time comparison:

```python
import hashlib, hmac

def verified(secret: bytes, body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header)
```

Answer with any `2xx` once the event is safely yours; the body is ignored.
Redirects are not followed.

| response                  | the relay                                              |
| ------------------------- | ------------------------------------------------------ |
| `2xx`                     | marks the delivery done                                |
| `408`, `5xx`, no response | retries with backoff, for up to 72 hours               |
| `429`                     | waits for `Retry-After` seconds (at most an hour), then retries |
| `3xx`, any other `4xx`    | stops and marks the delivery failed, until it is requeued |

An attempt is abandoned after 10 seconds. A receiver doing slow work, such as
calling a model, should accept the event, answer, and do the work afterwards.

## NATS JetStream

When the relay is run with `FORMS_NATS_URL`, its deliveries travel through a
JetStream stream, `FORMS_RELAY` unless renamed. That stream is the relay's own
work queue, not an event feed: a message is there only until the destination
it is addressed to has taken it. To receive events, add a `webhook`
destination. To watch the queue:

```sh
nats stream info FORMS_RELAY
nats consumer info FORMS_RELAY forms-relay-<destination>
```

Each message is one delivery, published to `forms.deliver.<destination>` as a
binary-mode CloudEvent: the attributes are `ce-` headers, `content-type` is
`application/json`, and the body is the data object above.

| header                 |                                                         |
| ---------------------- | ------------------------------------------------------- |
| `Forms-Relay-Delivery` | the delivery's row id in the relay's database           |
| `Forms-Relay-Kind`     | `submission`, or `burst_notice` for a chat digest       |
| `Nats-Msg-Id`          | names one publication of the delivery, so a publish repeated within the stream's duplicate window is stored once |

Each relay needs a stream and subject of its own. Two relays sharing them,
such as a staging and a production instance on one NATS account, would take
each other's messages; set `FORMS_NATS_STREAM` and `FORMS_NATS_SUBJECT` on one
of them. A relay leaves alone, and logs an error for, any message that does
not match its database. If you create the stream yourself, give it work-queue
retention and no age, message or size limit: the relay refuses to use a stream
that can discard a delivery.

A consumer named `forms-relay-<destination>` acknowledges a message when the
destination accepts the delivery, asks for it again after a backoff when the
attempt fails, and terminates it when the delivery is given up on. A message
whose delivery is already finished in the database is dropped, which is what
makes a duplicate in the stream harmless.
