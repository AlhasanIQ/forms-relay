package forms

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "forms.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func accept(t *testing.T, store *Store, sub Submission, destinations ...string) Submission {
	t.Helper()
	duplicate, err := store.Accept(&sub, fingerprint(sub), 0, func(*Submission) []PlannedDelivery {
		var planned []PlannedDelivery
		for _, name := range destinations {
			planned = append(planned, PlannedDelivery{name, KindSubmission})
		}
		return planned
	})
	if err != nil || duplicate {
		t.Fatalf("Accept: duplicate=%v err=%v", duplicate, err)
	}
	return sub
}

// A database from the first release has neither the later submission columns
// nor an outbox. Opening it must add both, keep every row, and -- the part
// that would be loud if wrong -- queue nothing for submissions that were
// already announced before the outbox existed.
func TestOpenStoreUpgradesFirstReleaseDatabaseWithoutReannouncing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forms.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE submissions (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			site       TEXT NOT NULL,
			outcome    TEXT NOT NULL,
			name       TEXT,
			email      TEXT,
			phone      TEXT,
			company    TEXT,
			message    TEXT,
			topic      TEXT,
			ip         TEXT,
			user_agent TEXT,
			origin     TEXT,
			honeypot   INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO submissions (site, outcome, name, email) VALUES ('example', 'sent', 'Existing Row', 'old@example.com');
	`); err != nil {
		t.Fatalf("seed first-release schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore on first-release database: %v", err)
	}
	defer store.Close()

	due, err := store.Due("chat", 10)
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("upgrade queued %d deliveries for historical rows, want 0", len(due))
	}

	accept(t, store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com"), Referer: "https://example.com/contact"}, "chat")
	if n := mustCount(t, store, "example", OutcomeSent); n != 2 {
		t.Fatalf("sent rows = %d, want 2 (1 historical + 1 new)", n)
	}
	if due, _ = store.Due("chat", 10); len(due) != 1 || due[0].Submission.Value("name") != "Ada" {
		t.Fatalf("due = %+v, want only the new submission", due)
	}
}

// Migration runs on every open, so it has to be safe to run twice.
func TestOpenStoreMigrationIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forms.db")
	for i := 0; i < 3; i++ {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		if err := store.Log(Submission{Site: "example", Outcome: OutcomeInvalid, Fields: contact("name", "Ada")}); err != nil {
			t.Fatalf("log %d: %v", i, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close %d: %v", i, err)
		}
	}
}

func TestAcceptStoresSubmissionAndDeliveriesTogether(t *testing.T) {
	store := openTestStore(t)
	sub := accept(t, store, Submission{
		Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com", "message", "hello"),
		SpamScore: 25, SpamSignals: []string{SignalLink},
	}, "chat", "bus")
	if sub.EventID == "" || sub.ID == 0 {
		t.Fatalf("Accept did not assign identifiers: %+v", sub)
	}

	for _, name := range []string{"chat", "bus"} {
		due, err := store.Due(name, 10)
		if err != nil || len(due) != 1 {
			t.Fatalf("Due(%s) = %d rows, err %v; want 1", name, len(due), err)
		}
		got := due[0].Submission
		if got.EventID != sub.EventID || got.Value("message") != "hello" || got.SpamScore != 25 ||
			len(got.SpamSignals) != 1 || got.SpamSignals[0] != SignalLink || got.CreatedAt.IsZero() {
			t.Fatalf("Due(%s) round-trip lost fields: %+v", name, got)
		}
	}
}

func TestAcceptTreatsRepeatWithinWindowAsDuplicate(t *testing.T) {
	store := openTestStore(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	planned := 0
	submit := func() bool {
		sub := Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com", "message", "hello")}
		duplicate, err := store.Accept(&sub, fingerprint(sub), 10*time.Minute, func(*Submission) []PlannedDelivery {
			planned++
			return []PlannedDelivery{{"chat", KindSubmission}}
		})
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		return duplicate
	}

	if submit() {
		t.Fatal("first submission reported as duplicate")
	}
	now = now.Add(9 * time.Minute)
	if !submit() {
		t.Fatal("repeat inside the window was not a duplicate")
	}
	now = now.Add(2 * time.Minute)
	if submit() {
		t.Fatal("repeat after the window is a new submission, not a duplicate")
	}
	if planned != 2 {
		t.Fatalf("deliveries planned %d times, want 2 (never for a duplicate)", planned)
	}
	if n := mustCount(t, store, "example", OutcomeDuplicate); n != 1 {
		t.Fatalf("duplicate rows = %d, want 1", n)
	}
}

// The requeue command is a second process writing to the same file. Neither
// side may fail because the other holds the write lock.
func TestRequeueFromAnotherProcessDoesNotFailSubmissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forms.db")
	service, err := OpenStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer service.Close()
	command, err := OpenStore(path)
	if err != nil {
		t.Fatalf("open second handle: %v", err)
	}
	defer command.Close()

	stop := make(chan struct{})
	requeued := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				requeued <- nil
				return
			default:
			}
			if _, err := command.Requeue("", false); err != nil {
				requeued <- err
				return
			}
		}
	}()
	for i := range 300 {
		sub := Submission{Site: "example", Fields: contact("name", "Ada", "email", fmt.Sprintf("ada%d@example.com", i))}
		if _, err := service.Accept(&sub, fingerprint(sub), 10*time.Minute, func(*Submission) []PlannedDelivery {
			return []PlannedDelivery{{"chat", KindSubmission}}
		}); err != nil {
			t.Fatalf("Accept %d while requeue runs: %v", i, err)
		}
	}
	close(stop)
	if err := <-requeued; err != nil {
		t.Fatalf("Requeue while the service writes: %v", err)
	}
}

func TestOutboxLifecycle(t *testing.T) {
	store := openTestStore(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	accept(t, store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")
	id := func() int64 {
		t.Helper()
		due, err := store.Due("chat", 10)
		if err != nil || len(due) != 1 {
			t.Fatalf("Due = %d rows, err %v; want 1", len(due), err)
		}
		return due[0].ID
	}

	// A retry is not due until its time comes.
	if err := store.MarkRetry(id(), now.Add(time.Minute), "boom"); err != nil {
		t.Fatalf("MarkRetry: %v", err)
	}
	if due, _ := store.Due("chat", 10); len(due) != 0 {
		t.Fatalf("delivery due %d before its retry time", len(due))
	}
	if at, ok, _ := store.NextDue("chat"); !ok || !at.Equal(now.Add(time.Minute)) {
		t.Fatalf("NextDue = %v, %v; want the retry time", at, ok)
	}
	now = now.Add(time.Minute)

	// A failed delivery stays failed until requeued, and is visible while it is.
	if err := store.MarkFailed(id(), "rejected"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	stats, _ := store.OutboxStats()
	if len(stats) != 1 || stats[0].Failed != 1 || stats[0].Pending != 0 {
		t.Fatalf("stats = %+v, want one failed", stats)
	}
	if n, err := store.Requeue("other", false); err != nil || n != 0 {
		t.Fatalf("Requeue(other) = %d, %v; want 0", n, err)
	}
	if n, err := store.Requeue("", false); err != nil || n != 1 {
		t.Fatalf("Requeue = %d, %v; want 1", n, err)
	}

	if err := store.MarkDelivered(id()); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	if stats, _ := store.OutboxStats(); len(stats) != 0 {
		t.Fatalf("stats after delivery = %+v, want none", stats)
	}
}

// A row written before forms were configurable has no fields column value. It
// can still be delivered -- by a requeue, or because it was pending across the
// upgrade -- and must read as the contact form it was.
func TestRowsWithoutFieldsReadAsTheOriginalForm(t *testing.T) {
	store := openTestStore(t)
	sub := accept(t, store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com", "message", "hello")}, "chat")
	if _, err := store.db.Exec(`UPDATE submissions SET fields = NULL WHERE id = ?`, sub.ID); err != nil {
		t.Fatal(err)
	}
	due, err := store.Due("chat", 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("Due = %d rows, err %v", len(due), err)
	}
	got := due[0].Submission
	if len(got.Fields) != 5 || got.Value("name") != "Ada" || got.role(RoleEmail) != "ada@example.com" || got.role(RoleMessage) != "hello" {
		t.Fatalf("fields rebuilt from the named columns = %+v", got.Fields)
	}
	if text := formatText(got); !strings.Contains(text, "Name: Ada\nEmail: ada@example.com\nPhone: n/a\nCompany: n/a\n") {
		t.Fatalf("an old row is shown differently:\n%s", text)
	}
}

// One damaged row must not hold up the deliveries queued behind it.
func TestUnreadableFieldsDoNotBlockTheQueue(t *testing.T) {
	store := openTestStore(t)
	bad := accept(t, store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")
	accept(t, store, Submission{Site: "example", Fields: contact("name", "Bob", "email", "bob@example.com")}, "chat")
	if _, err := store.db.Exec(`UPDATE submissions SET fields = '{not json' WHERE id = ?`, bad.ID); err != nil {
		t.Fatal(err)
	}
	due, err := store.Due("chat", 10)
	if err != nil || len(due) != 2 || due[0].Submission.Value("name") != "Ada" || due[1].Submission.Value("name") != "Bob" {
		t.Fatalf("Due = %+v, err %v; want both rows, the damaged one from its named columns", due, err)
	}
}

func TestFieldsOfAnyFormSurviveStorage(t *testing.T) {
	store := openTestStore(t)
	fields := []Field{
		{Name: "full_name", Label: "Customer", Role: RoleName, Value: "Ada"},
		{Name: "budget", Label: "Budget", Value: "2500"},
		{Name: "note", Label: "Note", Role: RoleMessage, Value: ""},
	}
	accept(t, store, Submission{Site: "example", Fields: fields}, "chat")
	due, err := store.Due("chat", 10)
	if err != nil || len(due) != 1 || !slices.Equal(due[0].Submission.Fields, fields) {
		t.Fatalf("Due = %+v, err %v; want the fields as stored", due, err)
	}
}
