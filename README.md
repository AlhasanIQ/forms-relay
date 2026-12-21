# forms-relay

A self-hosted backend for the contact forms of static sites. One small Go
binary accepts submissions from any number of sites, stores every one in
SQLite, and delivers each to the places your routing rules pick: Telegram,
Discord, a signed webhook, or several at once.

It is built around two promises:

- **A spam control may refuse a bot, but never quietly costs a person their
  message.** Doubtful submissions are scored and rerouted, not dropped.
- **A submission answered `sent` is delivered.** It is committed to disk with
  the deliveries it is owed before the visitor gets a response, and each
  delivery is retried across outages and restarts until it succeeds. SQLite
  alone is enough for that; NATS JetStream can carry the deliveries instead.

```
 browser ──POST /api/contact──▶ checks ──▶ SQLite ──▶ delivery ──▶ Telegram
                                 honeypot   submission   one worker   Discord
                                 same-site  + outbox,    per          webhook
                                 validation one          destination,
                                 duplicate  transaction  with retry
                                                           │    ▲
                                                           ▼    │  optional
                                                        NATS JetStream
```

## Quick start

```sh
go install github.com/AlhasanIQ/forms-relay@latest

FORMS_SITES=example=https://example.com \
TELEGRAM_BOT_TOKEN=123456:ABC... TELEGRAM_CHAT_ID=-1001234567890 \
forms-relay
```

Then point a form at it:

```html
<form method="post" action="/api/contact">
  <input type="hidden" name="site" value="example">
  <input type="hidden" name="returnTo" value="/contact.html">
  <input name="name" required>
  <input name="email" type="email" required>
  <textarea name="message"></textarea>
  <!-- Honeypot: hide it with CSS. People leave it empty; bots fill it in. -->
  <input name="company_website" tabindex="-1" autocomplete="off" class="hidden">
  <button>Send</button>
</form>
```

Serve `/api/contact` from the same origin as the site through your reverse
proxy ([ops/Caddyfile.example](ops/Caddyfile.example)), or post to it
cross-origin with `fetch()`; CORS is answered for the configured sites.

## The endpoint

`POST /api/contact` accepts `application/x-www-form-urlencoded` or
`multipart/form-data`, up to 1 MiB. Files in a multipart body are ignored.

The relay reads three fields itself, on every form:

| field      | required | notes                                                        |
| ---------- | -------- | ------------------------------------------------------------ |
| `site`     | yes      | a site name from `FORMS_SITES`                               |
| `topic`    | no       | free-form label for routing; defaults to `contact`           |
| `returnTo` | no       | where to send a no-JS visitor; kept to the site's own origin |

Every other field belongs to the site's [form](#forms). Unless you declare
your own, that is a contact form:

| field             | required | notes                                                           |
| ----------------- | -------- | --------------------------------------------------------------- |
| `name`            | yes      | at least 2 characters                                           |
| `email`           | yes      | lowercased                                                      |
| `phone`           | no       |                                                                 |
| `company`         | no       |                                                                 |
| `message`         | no       | up to 2000 characters                                           |
| `company_website` | no       | honeypot: if filled, the submission is stored and not delivered |

A field the form does not declare is ignored.

With `Accept: application/json` the answer is `{"ok":true,"status":"sent"}`, or
`{"ok":false,"status":"…"}` with a 4xx or 5xx. Without it, the answer is a
`303` to `returnTo` (or the site root) with `?contact=<status>` appended, which
is the path a form takes with JavaScript off.

| status         | code | meaning                                                  |
| -------------- | ---- | -------------------------------------------------------- |
| `sent`         | 200  | stored and queued for delivery                           |
| `accepted`     | 200  | honeypot was filled; the bot is told nothing more        |
| `invalid`      | 400  | a field broke one of the form's rules                    |
| `unknown_site` | 400  | `site` is not configured                                 |
| `bad_origin`   | 403  | not posted from the site's own page                      |
| `too_large`    | 413  | the request is over 1 MiB; nothing was stored            |
| `server_error` | 500  | the submission could not be stored; nothing was accepted |

An `invalid` JSON answer says which fields were refused and why, so a page can
show the problem beside the input:

```json
{"ok": false, "status": "invalid", "errors": {"email": "invalid", "plan": "required"}}
```

| reason         | the value                                             |
| -------------- | ----------------------------------------------------- |
| `required`     | is missing or blank                                   |
| `too_short`    | has fewer characters than `min_length`                |
| `invalid`      | is not of the field's `type`, or misses its `pattern` |
| `not_allowed`  | is not in `one_of`                                    |
| `out_of_range` | is a number outside `min` and `max`                   |

`GET /healthz` (also at `/api/contact/healthz`) checks the database and reports
the running commit.

## Configuration

The environment configures the service ([.env.example](.env.example)):

| variable                       | default         |                                              |
| ------------------------------ | --------------- | -------------------------------------------- |
| `FORMS_SITES`                  | required        | `name=origin` pairs, comma-separated         |
| `FORMS_ADDR`                   | `:4400`         | listen address                               |
| `FORMS_METRICS_ADDR`           | off             | private listen address for `/metrics`        |
| `FORMS_DB_PATH`                | `data/forms.db` | SQLite file                                  |
| `FORMS_CONFIG`                 | none            | routing file; see [Routing](#routing)        |
| `FORMS_REQUIRE_ORIGIN`         | `true`          | require a same-site `Origin`                 |
| `FORMS_ALLOW_REFERER_FALLBACK` | `false`         | also accept a same-site `Referer`            |
| `FORMS_DUPLICATE_WINDOW`       | `10m`           | deliver an identical repeat once per window  |
| `FORMS_BURST_WINDOW`           | `10s`           | burst window, per address                    |
| `FORMS_BURST_LIMIT`            | `5`             | individual chat messages per address per window |
| `FORMS_FRAGMENT_SITES`         | none            | sites whose no-JS redirect is `/#contact-sent` or `/#contact-error` |
| `FORMS_NATS_URL`               | none            | deliver through NATS JetStream; see [Delivery](#delivery) |
| `FORMS_NATS_STREAM`, `FORMS_NATS_SUBJECT` | `FORMS_RELAY`, `forms.deliver` | stream and subject prefix used with NATS |
| `TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID` | none  | without a routing file: the chat submissions go to |
| `FORMS_DISCORD_SITE`, `FORMS_DISCORD_CHANNEL_ID`, `FORMS_DISCORD_BOT_TOKEN` | none | without a routing file: one site whose submissions go to a Discord channel instead |

Without a routing file, the last two rows are the routing. Submissions from
`FORMS_DISCORD_SITE` go to that Discord channel and never to Telegram; all
others go to the Telegram chat. A site that neither covers is stored and not
delivered. The three Discord variables go together, and a partial set stops
the service at startup.

A site listed in `FORMS_FRAGMENT_SITES` gets its no-JS result as a fragment on
the site root, `/#contact-sent` or `/#contact-error`, instead of a `?contact=`
parameter on `returnTo`. A static page can show a confirmation from a fragment
with CSS `:target` alone.

## Forms

A form is the list of fields a site's endpoint accepts and the rules each value
must meet. Declare one in the [routing file](#routing) for every site whose
form is not the contact form above:

```toml
[[forms]]
sites = ["shop"]          # leave out to replace the default form for every other site
honeypot = "fax"          # default: company_website

[[forms.fields]]
name = "full_name"
label = "Customer"        # shown in chats; default: the name, capitalised
role = "name"
required = true
min_length = 2

[[forms.fields]]
name = "reply_to"
type = "email"
role = "email"
required = true

[[forms.fields]]
name = "plan"
one_of = ["starter", "team"]
required = true

[[forms.fields]]
name = "details"
role = "message"
max_length = 4000
```

Fields are shown in chats in the order they are declared.

| key          | default  |                                                                  |
| ------------ | -------- | ---------------------------------------------------------------- |
| `name`       | required | the form field's name: a letter, then letters, digits, `_` or `-` |
| `label`      | from `name` | what the field is called in a chat                            |
| `type`       | `text`   | `text`, `email` (lowercased), `url` (http or https) or `number`  |
| `role`       | none     | `name`, `email` or `message`; see below                          |
| `required`   | `false`  | refuse a submission without a value                              |
| `min_length` | `0`      | fewest characters in a value that is present                     |
| `max_length` | `1000`   | a longer value is shortened to this, not refused; at most 10000  |
| `pattern`    | none     | [RE2](https://github.com/google/re2/wiki/Syntax) expression the whole value must match |
| `one_of`     | none     | the only values accepted                                         |
| `multiple`   | `false`  | accept the field several times, as a group of checkboxes sends it; each value must pass the rules, and they are joined with `, ` (values that no longer fit in `max_length` are left off) |
| `min`, `max` | none     | bounds of a `number`, inclusive                                  |

A blank optional field passes every rule. Rules are checked on the value as it
is kept, after it has been trimmed and shortened. A field sent more than once
keeps its first value unless it is `multiple`. A form may declare up to 40 fields,
and cannot declare `site`, `topic`, `returnTo` or its own honeypot.

A **role** tells the relay what a field means, whatever it is called. At most
one field holds each:

| role      | effect                                                                              |
| --------- | ----------------------------------------------------------------------------------- |
| `name`    | a URL in it is the `url_in_name` [spam signal](#spam-score)                         |
| `email`   | named in the digest a chat gets during a [burst](#spam-controls)                    |
| `message` | scored for links and markup; shown last in a chat, and the part shortened if the chat's length limit requires it |

A form with no `message` field is never scored for links.

`forms-relay check` prints every form with its rules. A stored submission keeps
its labels and roles, so one accepted before a form changed is still delivered
as it was submitted.

## Routing

Set `FORMS_CONFIG` to a TOML file to name several destinations and decide which
submissions go where. The same file holds the [forms](#forms). [routing.example.toml](routing.example.toml) is a
complete, commented file; the short version:

```toml
[destinations.inbox]
type = "telegram"
token_env = "TELEGRAM_BOT_TOKEN"
chat_id = "-1001234567890"

[destinations.sales]
type = "discord"
token_env = "DISCORD_BOT_TOKEN"
channel_id = "123456789012345678"

[destinations.triage]
type = "webhook"
url = "https://triage.internal.example/forms"
secret_env = "TRIAGE_WEBHOOK_SECRET"

[[routes]]                       # doubtful: to triage, and nowhere else
name = "suspect"
when = { min_spam_score = 50 }
to = ["triage"]
stop = true

[[routes]]                       # sales enquiries: to sales as well
name = "sales"
when = { message = '(?i)\b(pricing|quote)\b' }
to = ["sales"]

[[routes]]                       # everything that got this far
name = "everything"
to = ["inbox"]
```

Routes are evaluated top to bottom. A submission goes to the destinations of
every route it matches, once each, so listing several destinations or matching
several routes is how one submission reaches several places. `stop = true`
ends evaluation at a match.

The file is validated at startup, and the service refuses to start on an
unknown key, an unknown destination, a malformed URL or regular expression, a
secret variable that is unset, or a last route that has a `when`. That final
rule is what guarantees nothing is stored without being delivered somewhere. `forms-relay check` runs the same validation and prints the result:

```
$ forms-relay check
sites
  example          https://example.com
destinations
  inbox            telegram
  sales            discord
  triage           webhook
delivery
  from the SQLite outbox
routes
  suspect          spam score >= 50 -> triage (stop)
  sales            message ~ /(?i)\b(pricing|quote)\b/ -> sales
  everything       everything -> inbox
```

### Conditions

Every condition in a `when` must hold. A list holds if any of its values does.

| key                                   | holds when                                            |
| ------------------------------------- | ----------------------------------------------------- |
| `site`, `topic`                       | the submission's value is in the list                 |
| `min_spam_score`, `max_spam_score`    | the [spam score](#spam-score) is within the bound, inclusive |
| `spam_signal`                         | the submission has any of the listed signals          |
| `fields`                              | each named field matches its [RE2](https://github.com/google/re2/wiki/Syntax) expression somewhere in its value: `fields = { plan = "^team$" }` |
| `name`, `email`, `company`, `message` | shorthand for `fields` on the default form's fields   |

A condition on a field the submission's form does not have never holds, and a
condition on a field no form declares stops the service at startup.

### Destinations

Secrets are never written in the file. A key ending in `_env` names the
environment variable that holds the value.

| type       | keys                                  | sends                                          |
| ---------- | ------------------------------------- | ---------------------------------------------- |
| `telegram` | `token_env`, `chat_id`, `thread_id`?  | a plain-text message from a bot                |
| `discord`  | `token_env`, `channel_id`             | a message from a bot that can View Channel and Send Messages |
| `discord`  | `url_env`, `thread_id`?               | the same message, through a channel webhook    |
| `webhook`  | `url` or `url_env`, `secret_env`?     | a JSON CloudEvent, HMAC-signed if a secret is set |

`webhook` is the hand-off to software: a triage agent, a classifier that
decides what to do with a doubtful message, a CRM. Its payload, and how to
verify the signature, are in [docs/events.md](docs/events.md).

Text typed by a visitor is inert wherever it lands. Telegram messages carry no
`parse_mode`. Discord messages have markdown escaped, mentions disabled and
link previews suppressed, so a message cannot ping `@everyone` or disguise a
link. A Discord channel is usually shared, so the visitor's IP address is not
posted there; it stays in the database.

## Spam controls

Checks run in this order.

**1. Honeypot.** A submission with the form's honeypot field filled in
(`company_website` unless the form names another) is stored as `honeypot` and
answered as if it had worked.

**2. Same-site check (`bad_origin`).** Browsers attach `Origin` to every POST,
including a plain no-JS form submission, so a request without the site's own
origin did not come from the form. It is rejected with `403`.

This is the load-bearing control. Replayed against two months of traffic on
the sites this was written for, it rejected 22 of the 24 submissions that had
reached the inbox. It keys on the request rather than the network address, so
it cannot mistake a crowd behind one NAT address for abuse. `FORMS_REQUIRE_ORIGIN=false` turns it off without a redeploy.

`Referer` is not accepted in place of `Origin`. It was at first, as insurance
for a browser that might omit `Origin`. No browser ever used that path, and
within twelve hours of the check going live the bots had switched from bare
POSTs to a forged same-site `Referer`. `FORMS_ALLOW_REFERER_FALLBACK=true`
restores it if a real visitor is ever turned away.

**3. Duplicate suppression (`duplicate`).** A repeat of an identical submission
within `FORMS_DUPLICATE_WINDOW` is stored but not delivered again. The
fingerprint is content only (the site and every field of the form), never the address,
so twenty people behind one IP are twenty distinct submissions. The visitor is
told `sent` either way.

**4. Burst coalescing.** Once one address exceeds `FORMS_BURST_LIMIT`
submissions to a site per `FORMS_BURST_WINDOW`, Telegram and Discord
destinations get a single digest per window in place of each message. The same
happens when a chat has been sent more than 10 messages in 10 seconds from all
addresses together, which bounds what a distributed flood can post. Nothing is
rejected or discarded: every submission is stored, and webhook destinations
still receive every one, marked with the `burst` signal.

There is no rejection by IP address. It cannot tell a conference booth of
visitors on one network from a single bot, and its failure mode, a silently
dropped lead, is worse than the spam it prevents.

### Spam score

Each accepted submission gets a score from 0 to 100: the sum of the weights of
the signals it shows, capped. The score never rejects anything. It exists so a
route can send a doubtful message to triage instead of the inbox.

| signal            | weight | shown when                                              |
| ----------------- | -----: | ------------------------------------------------------- |
| `link`            |     25 | the message contains a URL                              |
| `many_links`      |     25 | the message contains three or more URLs                 |
| `markup`          |     30 | the message contains an HTML anchor or BBCode link      |
| `url_in_name`     |     40 | the name field contains a URL                           |
| `no_origin`       |     40 | accepted without an `Origin` header, which requires the same-site check to be relaxed |
| `no_user_agent`   |     30 | the request had no `User-Agent`                         |
| `scripted_client` |     30 | the `User-Agent` is an HTTP library or command-line tool |
| `burst`           |     20 | the sender's address is over the burst limit            |

These are heuristics about form and transport, not a classifier: a bot driving
a real browser and writing plain prose scores 0. For a judgment about content,
route to a `webhook` and let a model or a person decide there.

## Delivery

An accepted submission and one outbox row per destination are written in a
single SQLite transaction, and only then is the visitor answered `sent`. A
worker per destination makes the deliveries, so one slow or failing destination
does not hold up another.

By default the outbox makes the deliveries itself, and SQLite is the only
moving part. Set `FORMS_NATS_URL` and they go through NATS JetStream instead:
the outbox publishes each delivery to `forms.deliver.<destination>`, and a
durable consumer per destination makes it and acknowledges the message only
once the destination has taken it. JetStream then holds the queue and does the
redelivery, where it can be inspected and outlives the relay; SQLite stays the
record of what was delivered and what was given up on. The guarantees below
are the same either way.

NATS never stands between a visitor and `sent`. With NATS unreachable,
submissions are accepted as usual and their deliveries wait in the outbox
until it can publish them. The relay creates the stream (work-queue retention,
file storage) and its consumers if they do not exist, so its NATS user needs
JetStream API access; credentials go in the URL
(`nats://user:password@host:4222`). Give each relay instance its own stream
and subject. [docs/events.md](docs/events.md) describes
the messages.

- **Retry.** A failed attempt is retried after 5 seconds, doubling to a ceiling
  of 15 minutes. A `429` pauses that destination for as long as it asks, up
  to an hour.
- **Restart.** Pending deliveries live in the database. A crash, a deploy or a
  reboot delays them and does not lose them.
- **Giving up.** A delivery the destination rejects outright (a `3xx` or `4xx`,
  such as a revoked token or a deleted webhook) is not retried, and neither is one that
  has been failing for 72 hours. Both are marked failed and kept. After fixing the
  cause, `forms-relay requeue [destination]` makes them pending again. It is
  safe to run while the service is up, which picks them up within 30 seconds.
  If a NATS stream is lost with deliveries in it, `requeue -queued` publishes
  them again from the database.
- **At least once.** A process killed between a send and recording it sends
  again on restart, so a chat can rarely show a message twice. Webhook
  receivers get a stable event id to deduplicate on.

Changing the routing file affects new submissions only. Deliveries already
queued for a destination that was removed stay pending, visible in
`forms_relay_outbox_pending`, until the destination is restored.

## Metrics

`FORMS_METRICS_ADDR` serves Prometheus metrics at `/metrics`. Every series is
published as zero from startup, so an alert can tell "none" from "missing".

| metric                                                 |                                                 |
| ------------------------------------------------------ | ----------------------------------------------- |
| `forms_relay_build_info{commit}`                       | the running release                             |
| `forms_relay_submissions_total{site,outcome}`          | attempts: `sent`, `honeypot`, `invalid`, `unknown_site`, `bad_origin`, `duplicate`; `site="unknown"` for any site not configured |
| `forms_relay_route_matches_total{route}`               | accepted submissions each route matched         |
| `forms_relay_unrouted_total{site}`                     | accepted submissions no route matched: stored, not delivered |
| `forms_relay_notifications_total{destination,result}`  | `sent`, `retried` (an attempt failed and will be made again), `failed` (gave up), `coalesced` (folded into a burst digest) |
| `forms_relay_outbox_pending{destination}`              | deliveries not yet made, in the outbox or in NATS |
| `forms_relay_outbox_oldest_pending_seconds{destination}` | age of the oldest one waiting                 |
| `forms_relay_outbox_failed{destination}`               | deliveries given up on, awaiting `requeue`      |

Two alerts cover delivery: `forms_relay_outbox_failed > 0`, and
`forms_relay_outbox_oldest_pending_seconds` above what you are willing to wait.

## Deploy

The binary is static (`modernc.org/sqlite` is pure Go):

```sh
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-X github.com/AlhasanIQ/forms-relay/internal/buildinfo.Commit=$(git rev-parse HEAD)" \
  -o forms-relay .
```

[ops/forms-relay.service](ops/forms-relay.service) is a hardened systemd unit
that reads `/etc/forms-relay/forms-relay.env` and keeps its database in
`/var/lib/forms-relay`.

Run it behind a reverse proxy that sets `X-Forwarded-For` itself and discards
the client's, as Caddy does by default. The relay takes the visitor's address
from the first entry of that header; the address is used for burst coalescing
and shown in notifications, never to reject.

The database is the only state. Back it up with `sqlite3 forms.db ".backup
copy.db"` while the service runs. Upgrades migrate it in place on start and
never re-deliver submissions that were stored before the upgrade.

## Develop

```sh
go test -race ./...
FORMS_SITES=example=http://localhost:8000 go run .
```

See [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities as described in
[SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
