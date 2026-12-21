package forms

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// Outcome classifies how a submission was handled. Every attempt is recorded.
type Outcome string

const (
	OutcomeSent        Outcome = "sent"         // valid, stored, queued for delivery
	OutcomeHoneypot    Outcome = "honeypot"     // bot filled the honeypot field
	OutcomeInvalid     Outcome = "invalid"      // failed validation
	OutcomeUnknownSite Outcome = "unknown_site" // site not in the allowlist
	OutcomeBadOrigin   Outcome = "bad_origin"   // not posted from the claimed site's page
	OutcomeDuplicate   Outcome = "duplicate"    // identical to a recent submission
)

// AllOutcomes lists every outcome the relay can record, so metrics publish a
// zero series for each one rather than only for those seen since boot.
var AllOutcomes = []Outcome{
	OutcomeSent, OutcomeHoneypot, OutcomeInvalid,
	OutcomeUnknownSite, OutcomeBadOrigin, OutcomeDuplicate,
}

// Submission is a single contact-form attempt, logged regardless of outcome.
type Submission struct {
	// ID and CreatedAt are assigned by the store. EventID is the stable public
	// identifier every destination sees, so a receiver can deduplicate a retry.
	ID        int64
	EventID   string
	CreatedAt time.Time

	Site    string
	Outcome Outcome
	Topic   string
	// Fields are the values of the site's form, in the form's order.
	Fields []Field

	IP        string
	UserAgent string
	Origin    string
	Referer   string
	Honeypot  bool

	// SpamScore and SpamSignals are set for accepted submissions only; see
	// scoreSpam.
	SpamScore   int
	SpamSignals []string
}

// DeliveryKind is what a destination is asked to send for a submission.
type DeliveryKind string

const (
	// KindSubmission is the submission itself.
	KindSubmission DeliveryKind = "submission"
	// KindBurstNotice is the digest that replaces per-message notifications in
	// a chat while one address is submitting faster than the burst limit.
	KindBurstNotice DeliveryKind = "burst_notice"
)

// PlannedDelivery is one outbox row to create alongside an accepted submission.
type PlannedDelivery struct {
	Destination string
	Kind        DeliveryKind
}

// Delivery statuses. A delivery starts pending. With NATS it becomes queued
// once JetStream has it, and stays so until a consumer finishes it.
const (
	StatusPending   = "pending"
	StatusQueued    = "queued"
	StatusDelivered = "delivered"
	StatusFailed    = "failed"
)

// Delivery is an outbox row joined with the submission it announces.
type Delivery struct {
	ID          int64
	Destination string
	Kind        DeliveryKind
	Status      string
	Attempts    int
	CreatedAt   time.Time
	Submission  Submission
}

// OutboxStat summarizes one destination's outbox for metrics. Pending counts
// every delivery not yet finished, queued in JetStream or not.
type OutboxStat struct {
	Destination   string
	Pending       int
	Failed        int
	OldestPending time.Time // zero when nothing is pending
}

// Store persists every submission and the outbox of deliveries owed for the
// accepted ones.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Submission timestamps keep SQLite's CURRENT_TIMESTAMP layout (UTC, second
// resolution) because databases created before the outbox existed already hold
// rows in it. Outbox timestamps are unix milliseconds.
const sqliteTime = "2006-01-02 15:04:05"

const schema = `
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS submissions (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	site         TEXT NOT NULL,
	outcome      TEXT NOT NULL,
	name         TEXT,
	email        TEXT,
	phone        TEXT,
	company      TEXT,
	message      TEXT,
	topic        TEXT,
	ip           TEXT,
	user_agent   TEXT,
	origin       TEXT,
	referer      TEXT,
	honeypot     INTEGER NOT NULL DEFAULT 0,
	created_at   TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	event_id     TEXT,
	fingerprint  TEXT,
	spam_score   INTEGER,
	spam_signals TEXT,
	fields       TEXT                      -- JSON: the form's fields, in order
);

CREATE TABLE IF NOT EXISTS deliveries (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	submission_id   INTEGER NOT NULL REFERENCES submissions (id),
	destination     TEXT NOT NULL,
	kind            TEXT NOT NULL,
	status          TEXT NOT NULL,            -- pending | queued | delivered | failed
	attempts        INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL,         -- unix ms
	last_error      TEXT,
	created_at      INTEGER NOT NULL,         -- unix ms
	finished_at     INTEGER,                  -- unix ms; delivered or failed
	UNIQUE (submission_id, destination)
);
`

// Indexes are created after migrate, because some of them cover columns that a
// pre-existing table only gains there.
const indexes = `
CREATE INDEX IF NOT EXISTS submissions_site_created_idx
	ON submissions (site, created_at);
CREATE INDEX IF NOT EXISTS submissions_outcome_idx
	ON submissions (outcome);
CREATE INDEX IF NOT EXISTS submissions_fingerprint_idx
	ON submissions (fingerprint, created_at) WHERE fingerprint IS NOT NULL;
CREATE INDEX IF NOT EXISTS deliveries_due_idx
	ON deliveries (destination, next_attempt_at) WHERE status = 'pending';
`

// addedColumns are the submissions columns introduced after the first release,
// in the order they were added. CREATE TABLE IF NOT EXISTS does not add them to
// a table that already exists.
var addedColumns = []struct{ name, ddl string }{
	{"referer", "TEXT"},
	{"event_id", "TEXT"},
	{"fingerprint", "TEXT"},
	{"spam_score", "INTEGER"},
	{"spam_signals", "TEXT"},
	{"fields", "TEXT"},
}

// The name, email, phone, company and message columns hold the fields of
// those names, for a form that has them, so the table stays readable with
// plain SQL. The fields column is the complete record. A row written before
// it existed has only the named columns; legacyFields rebuilds its fields.
func legacyFields(name, email, phone, company, message string) []Field {
	fields := []Field{}
	values := map[string]string{"name": name, "email": email, "phone": phone, "company": company, "message": message}
	for _, c := range defaultForm().Fields {
		fields = append(fields, Field{Name: c.Name, Label: c.Label, Role: c.Role, Value: values[c.Name]})
	}
	return fields
}

// OpenStore opens (creating if needed) the SQLite database at path and brings
// its schema up to date. Rows that predate the outbox get no deliveries: an
// upgrade never re-announces history.
func OpenStore(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	// The requeue command writes while the service is running. busy_timeout
	// makes each wait for the other, and _txlock=immediate takes the write
	// lock when a transaction begins: a deferred transaction that read before
	// the other process committed would fail outright instead of waiting.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// SQLite is a single writer; one connection keeps writes serialized and
	// avoids "database is locked" under concurrency.
	db.SetMaxOpenConns(1)
	for _, step := range []func(*sql.DB) error{
		func(db *sql.DB) error { _, err := db.Exec(schema); return err },
		migrate,
		func(db *sql.DB) error { _, err := db.Exec(indexes); return err },
	} {
		if err := step(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return &Store{db: db, now: time.Now}, nil
}

func migrate(db *sql.DB) error {
	for _, col := range addedColumns {
		has, err := hasColumn(db, "submissions", col.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE submissions ADD COLUMN ` + col.name + ` ` + col.ddl); err != nil {
			return fmt.Errorf("add submissions.%s: %w", col.name, err)
		}
	}
	return nil
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

const insertSubmission = `INSERT INTO submissions
	(site, outcome, name, email, phone, company, message, topic, ip, user_agent,
	 origin, referer, honeypot, created_at, event_id, fingerprint, spam_score, spam_signals, fields)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *Store) insert(x execer, sub *Submission, fingerprint string) error {
	sub.CreatedAt = s.now().UTC().Truncate(time.Second)
	var score any
	if sub.Outcome == OutcomeSent {
		score = sub.SpamScore
	}
	fields, err := json.Marshal(sub.Fields)
	if err != nil {
		return err
	}
	res, err := x.Exec(insertSubmission,
		sub.Site, string(sub.Outcome),
		nullify(sub.Value("name")), nullify(sub.Value("email")), nullify(sub.Value("phone")), nullify(sub.Value("company")),
		nullify(sub.Value("message")), nullify(sub.Topic), nullify(sub.IP), nullify(sub.UserAgent),
		nullify(sub.Origin), nullify(sub.Referer), boolToInt(sub.Honeypot),
		sub.CreatedAt.Format(sqliteTime), nullify(sub.EventID), nullify(fingerprint),
		score, nullify(strings.Join(sub.SpamSignals, ",")), string(fields),
	)
	if err != nil {
		return err
	}
	sub.ID, err = res.LastInsertId()
	return err
}

// Log records a submission that was not accepted. Nothing is delivered for it.
func (s *Store) Log(sub Submission) error {
	return s.insert(s.db, &sub, "")
}

// Accept stores a valid submission together with the deliveries it is owed, in
// one transaction. Once Accept returns nil the submission is durable: either it
// is a duplicate, or every planned delivery will be attempted until it succeeds
// or is given up on, across restarts.
//
// A submission whose fingerprint matches one accepted within window is stored
// as a duplicate and plan is not called. Otherwise plan decides the deliveries;
// it may fill in the submission's spam fields, and must not use the store.
func (s *Store) Accept(sub *Submission, fingerprint string, window time.Duration, plan func(*Submission) []PlannedDelivery) (duplicate bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if window > 0 {
		cutoff := s.now().Add(-window).UTC().Format(sqliteTime)
		var one int
		err := tx.QueryRow(
			`SELECT 1 FROM submissions
			 WHERE fingerprint = ? AND outcome = ? AND created_at > ? LIMIT 1`,
			fingerprint, string(OutcomeSent), cutoff,
		).Scan(&one)
		switch {
		case err == nil:
			sub.Outcome = OutcomeDuplicate
			if err := s.insert(tx, sub, fingerprint); err != nil {
				return false, err
			}
			return true, tx.Commit()
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}

	id, err := uuid.NewV7()
	if err != nil {
		return false, err
	}
	sub.EventID = id.String()
	sub.Outcome = OutcomeSent
	deliveries := plan(sub)
	if err := s.insert(tx, sub, fingerprint); err != nil {
		return false, err
	}
	now := s.now().UnixMilli()
	for _, d := range deliveries {
		if _, err := tx.Exec(
			`INSERT INTO deliveries (submission_id, destination, kind, status, next_attempt_at, created_at)
			 VALUES (?, ?, ?, 'pending', ?, ?)`,
			sub.ID, d.Destination, string(d.Kind), now, now,
		); err != nil {
			return false, err
		}
	}
	return false, tx.Commit()
}

const selectDelivery = `SELECT d.id, d.destination, d.kind, d.status, d.attempts, d.created_at,
	       s.id, s.event_id, s.created_at, s.site, s.name, s.email, s.phone, s.company,
	       s.message, s.topic, s.ip, s.user_agent, s.origin, s.referer,
	       s.spam_score, s.spam_signals, s.fields
	FROM deliveries d JOIN submissions s ON s.id = d.submission_id `

// Due returns up to limit pending deliveries for destination whose next attempt
// is due, oldest first.
func (s *Store) Due(destination string, limit int) ([]Delivery, error) {
	return s.deliveries(selectDelivery+
		`WHERE d.destination = ? AND d.status = 'pending' AND d.next_attempt_at <= ?
		 ORDER BY d.next_attempt_at, d.id LIMIT ?`,
		destination, s.now().UnixMilli(), limit)
}

// Delivery returns one delivery by id, whatever its status.
func (s *Store) Delivery(id int64) (Delivery, bool, error) {
	found, err := s.deliveries(selectDelivery+`WHERE d.id = ?`, id)
	if err != nil || len(found) == 0 {
		return Delivery{}, false, err
	}
	return found[0], true, nil
}

func (s *Store) deliveries(query string, args ...any) ([]Delivery, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Delivery
	for rows.Next() {
		var d Delivery
		sub := &d.Submission
		var (
			kind, created                                               string
			createdMs                                                   int64
			name, email, phone, company, message, topic, ip, ua, origin sql.NullString
			referer, eventID, signals, fields                           sql.NullString
			score                                                       sql.NullInt64
		)
		if err := rows.Scan(&d.ID, &d.Destination, &kind, &d.Status, &d.Attempts, &createdMs,
			&sub.ID, &eventID, &created, &sub.Site, &name, &email, &phone, &company,
			&message, &topic, &ip, &ua, &origin, &referer, &score, &signals, &fields,
		); err != nil {
			return nil, err
		}
		d.Kind = DeliveryKind(kind)
		d.CreatedAt = time.UnixMilli(createdMs)
		sub.Outcome = OutcomeSent
		sub.EventID = eventID.String
		sub.CreatedAt, _ = time.Parse(sqliteTime, created)
		// A fields value that cannot be read is treated like a missing one.
		// Failing here would fail the whole batch, and one damaged row would
		// hold up every delivery queued behind it.
		if fields.String == "" || json.Unmarshal([]byte(fields.String), &sub.Fields) != nil {
			sub.Fields = legacyFields(name.String, email.String, phone.String, company.String, message.String)
		}
		sub.Topic, sub.IP, sub.UserAgent = topic.String, ip.String, ua.String
		sub.Origin, sub.Referer = origin.String, referer.String
		sub.SpamScore = int(score.Int64)
		if signals.String != "" {
			sub.SpamSignals = strings.Split(signals.String, ",")
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// NextDue reports when destination's earliest pending delivery is due.
func (s *Store) NextDue(destination string) (at time.Time, ok bool, err error) {
	var ms sql.NullInt64
	err = s.db.QueryRow(
		`SELECT MIN(next_attempt_at) FROM deliveries WHERE destination = ? AND status = 'pending'`,
		destination,
	).Scan(&ms)
	if err != nil || !ms.Valid {
		return time.Time{}, false, err
	}
	return time.UnixMilli(ms.Int64), true, nil
}

// MarkQueued records that JetStream has taken a delivery. The outbox stops
// working on it; the destination's consumer finishes it. A delivery the
// consumer has already finished -- it can be that quick -- is left as it is.
func (s *Store) MarkQueued(id int64) error {
	_, err := s.db.Exec(`UPDATE deliveries SET status = 'queued' WHERE id = ? AND status = 'pending'`, id)
	return err
}

// MarkDelivered closes a delivery as done.
func (s *Store) MarkDelivered(id int64) error {
	_, err := s.db.Exec(
		`UPDATE deliveries SET status = 'delivered', attempts = attempts + 1,
		        last_error = NULL, finished_at = ? WHERE id = ?`,
		s.now().UnixMilli(), id,
	)
	return err
}

// MarkRetry records a failed attempt and schedules the next one.
func (s *Store) MarkRetry(id int64, next time.Time, cause string) error {
	_, err := s.db.Exec(
		`UPDATE deliveries SET attempts = attempts + 1, next_attempt_at = ?, last_error = ? WHERE id = ?`,
		next.UnixMilli(), cause, id,
	)
	return err
}

// MarkFailed records a last failed attempt and stops retrying. Requeue
// revives it.
func (s *Store) MarkFailed(id int64, cause string) error {
	_, err := s.db.Exec(
		`UPDATE deliveries SET status = 'failed', attempts = attempts + 1,
		        last_error = ?, finished_at = ? WHERE id = ?`,
		cause, s.now().UnixMilli(), id,
	)
	return err
}

// Requeue makes failed deliveries pending again, due immediately. An empty
// destination requeues all of them. With queued set it also takes back the
// deliveries handed to JetStream and not finished, for a stream that was lost.
// It returns how many were revived.
func (s *Store) Requeue(destination string, queued bool) (int64, error) {
	now := s.now().UnixMilli()
	// created_at restarts too: the give-up deadline is measured from it, and
	// it distinguishes this publication from the last in JetStream.
	res, err := s.db.Exec(
		`UPDATE deliveries SET status = 'pending', next_attempt_at = ?, created_at = ?, finished_at = NULL
		 WHERE (status = 'failed' OR (? AND status = 'queued')) AND (? = '' OR destination = ?)`,
		now, now, queued, destination, destination,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OutboxStats returns pending and failed counts for every destination that has
// either.
func (s *Store) OutboxStats() ([]OutboxStat, error) {
	rows, err := s.db.Query(
		`SELECT destination,
		        SUM(status IN ('pending', 'queued')),
		        SUM(status = 'failed'),
		        MIN(CASE WHEN status IN ('pending', 'queued') THEN created_at END)
		 FROM deliveries WHERE status IN ('pending', 'queued', 'failed')
		 GROUP BY destination ORDER BY destination`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxStat
	for rows.Next() {
		var st OutboxStat
		var oldest sql.NullInt64
		if err := rows.Scan(&st.Destination, &st.Pending, &st.Failed, &oldest); err != nil {
			return nil, err
		}
		if oldest.Valid {
			st.OldestPending = time.UnixMilli(oldest.Int64)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// CountByOutcome returns how many submissions match the given site and outcome.
func (s *Store) CountByOutcome(site string, outcome Outcome) (int, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM submissions WHERE site = ? AND outcome = ?`,
		site, string(outcome),
	).Scan(&n)
	return n, err
}

// Health verifies that SQLite is reachable and internally consistent.
func (s *Store) Health() error {
	var result string
	if err := s.db.QueryRow(`PRAGMA quick_check`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("sqlite quick_check: %s", result)
	}
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// nullify maps empty strings to SQL NULL so optional columns stay clean.
func nullify(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
