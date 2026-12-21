package forms

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

type dispatchFixture struct {
	t     *testing.T
	store *Store
	dest  *recorder
	disp  *Dispatcher
	now   time.Time
}

func newDispatchFixture(t *testing.T) *dispatchFixture {
	f := &dispatchFixture{t: t, store: openTestStore(t), dest: &recorder{}, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	f.store.now = func() time.Time { return f.now }
	f.restart()
	return f
}

// restart replaces the dispatcher, as a process restart would: nothing but the
// database carries over.
func (f *dispatchFixture) restart() {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f.disp = newDispatcher(f.store, map[string]Destination{"chat": f.dest}, newMetrics(nil, []string{"chat"}, nil), log)
	f.disp.now = func() time.Time { return f.now }
}

// pass makes every attempt that is due now, as one turn of the worker does.
func (f *dispatchFixture) pass() time.Duration {
	f.t.Helper()
	due, err := f.store.Due("chat", dueBatch)
	if err != nil {
		f.t.Fatalf("Due: %v", err)
	}
	var pause time.Duration
	for _, d := range due {
		if pause = f.disp.attempt(context.Background(), f.disp.log, f.dest, d); pause > 0 {
			break
		}
	}
	return pause
}

func (f *dispatchFixture) stats() OutboxStat {
	f.t.Helper()
	stats, err := f.store.OutboxStats()
	if err != nil {
		f.t.Fatalf("stats: %v", err)
	}
	if len(stats) == 0 {
		return OutboxStat{}
	}
	return stats[0]
}

// The durability claim, end to end: a destination that is down when a
// submission arrives, and a process that restarts in the meantime, delay the
// message and do not lose it.
func TestDeliveryIsRetriedAcrossFailuresAndRestarts(t *testing.T) {
	f := newDispatchFixture(t)
	f.dest.fail = func(attempt int) error {
		if attempt <= 3 {
			return errors.New("connection refused")
		}
		return nil
	}
	sub := accept(t, f.store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")

	wantWaits := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}
	for i, wait := range wantWaits {
		f.pass()
		if n := len(f.dest.deliveries()); n != i+1 {
			t.Fatalf("after pass %d: %d attempts, want %d", i+1, n, i+1)
		}
		// Not due again until the backoff has passed.
		f.now = f.now.Add(wait - time.Second)
		f.pass()
		if n := len(f.dest.deliveries()); n != i+1 {
			t.Fatalf("attempt %d was retried before its %s backoff", i+1, wait)
		}
		f.now = f.now.Add(time.Second)
		f.restart()
	}

	f.pass()
	got := f.dest.deliveries()
	if len(got) != 4 || got[3].Submission.EventID != sub.EventID || got[3].Attempts != 3 {
		t.Fatalf("final attempt = %+v, want the same event on its 4th try", got[len(got)-1])
	}
	if st := f.stats(); st.Pending != 0 || st.Failed != 0 {
		t.Fatalf("outbox = %+v, want empty", st)
	}
	f.pass()
	if len(f.dest.deliveries()) != 4 {
		t.Fatal("a delivered submission was sent again")
	}
}

func TestRejectedDeliveryStaysFailedUntilRequeued(t *testing.T) {
	f := newDispatchFixture(t)
	f.dest.fail = func(attempt int) error {
		if attempt == 1 {
			return &DeliveryError{Err: errors.New("destination returned 401"), Permanent: true}
		}
		return nil
	}
	accept(t, f.store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")

	f.pass()
	if st := f.stats(); st.Failed != 1 || st.Pending != 0 {
		t.Fatalf("outbox = %+v, want one failed", st)
	}
	f.now = f.now.Add(time.Hour)
	f.pass()
	if len(f.dest.deliveries()) != 1 {
		t.Fatal("a failed delivery was retried on its own")
	}

	if n, err := f.store.Requeue("chat", false); err != nil || n != 1 {
		t.Fatalf("Requeue = %d, %v", n, err)
	}
	f.pass()
	if st := f.stats(); len(f.dest.deliveries()) != 2 || st.Failed != 0 || st.Pending != 0 {
		t.Fatalf("after requeue: %d attempts, outbox %+v", len(f.dest.deliveries()), st)
	}
}

func TestDeliveryIsAbandonedAfterGiveUpAge(t *testing.T) {
	f := newDispatchFixture(t)
	f.dest.fail = func(int) error { return errors.New("connection refused") }
	accept(t, f.store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")

	f.pass()
	if st := f.stats(); st.Pending != 1 {
		t.Fatalf("outbox = %+v, want still pending", st)
	}
	f.now = f.now.Add(giveUpAfter)
	f.pass()
	if st := f.stats(); st.Failed != 1 || st.Pending != 0 {
		t.Fatalf("outbox = %+v, want abandoned after %s", st, giveUpAfter)
	}
}

// A rate limit pauses the whole destination: the rest of the queue must not be
// spent on requests the destination has already said it will refuse.
func TestRateLimitPausesTheDestination(t *testing.T) {
	f := newDispatchFixture(t)
	f.dest.fail = func(attempt int) error {
		if attempt == 1 {
			return &DeliveryError{Err: errors.New("rate limited (429)"), RetryAfter: 40 * time.Second}
		}
		return nil
	}
	for _, name := range []string{"Ada", "Grace"} {
		accept(t, f.store, Submission{Site: "example", Fields: contact("name", name, "email", "x@example.com")}, "chat")
	}

	if pause := f.pass(); pause != 40*time.Second {
		t.Fatalf("pause = %s, want the 40s the destination asked for", pause)
	}
	if n := len(f.dest.deliveries()); n != 1 {
		t.Fatalf("%d attempts during a rate limit, want 1", n)
	}
	f.now = f.now.Add(40 * time.Second)
	f.pass()
	if st := f.stats(); len(f.dest.deliveries()) != 3 || st.Pending != 0 {
		t.Fatalf("after the pause: %d attempts, outbox %+v; want both delivered", len(f.dest.deliveries()), st)
	}
}

// A destination cannot park its own queue past the give-up deadline by asking
// for an absurd wait.
func TestRetryAfterIsCapped(t *testing.T) {
	f := newDispatchFixture(t)
	f.dest.fail = func(int) error {
		return &DeliveryError{Err: errors.New("rate limited (429)"), RetryAfter: 1e6 * time.Hour}
	}
	accept(t, f.store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")

	if pause := f.pass(); pause != maxPause {
		t.Fatalf("pause = %s, want it capped at %s", pause, maxPause)
	}
	if at, ok, _ := f.store.NextDue("chat"); !ok || !at.Equal(f.now.Add(maxPause)) {
		t.Fatalf("next attempt at %v, want %v", at, f.now.Add(maxPause))
	}
}

func TestBackoff(t *testing.T) {
	for failures, want := range map[int]time.Duration{0: 5 * time.Second, 1: 10 * time.Second, 5: 160 * time.Second, 8: retryMax, 500: retryMax} {
		if got := backoff(failures); got != want {
			t.Errorf("backoff(%d) = %s, want %s", failures, got, want)
		}
	}
}

// Run must hand an interrupted attempt back to the outbox untouched.
func TestShutdownLeavesInterruptedDeliveryPending(t *testing.T) {
	store := openTestStore(t)
	started := make(chan struct{})
	blocked := destinationFunc(func(ctx context.Context, _ Delivery) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp := newDispatcher(store, map[string]Destination{"chat": blocked}, newMetrics(nil, []string{"chat"}, nil), log)
	accept(t, store, Submission{Site: "example", Fields: contact("name", "Ada", "email", "ada@example.com")}, "chat")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { disp.Run(ctx); close(done) }()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}

	due, err := store.Due("chat", 10)
	if err != nil || len(due) != 1 || due[0].Attempts != 0 {
		t.Fatalf("due = %+v, err %v; want the delivery pending with no attempt counted", due, err)
	}
}

type destinationFunc func(context.Context, Delivery) error

func (f destinationFunc) Deliver(ctx context.Context, d Delivery) error { return f(ctx, d) }
