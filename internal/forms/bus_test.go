package forms

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// natsFixture is a real NATS server with JetStream, embedded in the test. It
// can be stopped and started again on the same port and storage, which is
// what a broker outage looks like to the relay.
type natsFixture struct {
	t    *testing.T
	opts server.Options
	srv  *server.Server
}

func newNATSFixture(t *testing.T) *natsFixture {
	t.Helper()
	f := &natsFixture{t: t, opts: server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	}}
	f.start()
	// Later starts reuse the port the first one was given.
	_, port, _ := net.SplitHostPort(f.srv.Addr().String())
	f.opts.Port, _ = strconv.Atoi(port)
	t.Cleanup(f.stop)
	return f
}

func (f *natsFixture) start() {
	f.t.Helper()
	opts := f.opts
	srv, err := server.NewServer(&opts)
	if err != nil {
		f.t.Fatalf("nats server: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		f.t.Fatal("nats server did not start")
	}
	f.srv = srv
}

func (f *natsFixture) stop() {
	if f.srv != nil {
		f.srv.Shutdown()
		f.srv.WaitForShutdown()
		f.srv = nil
	}
}

func (f *natsFixture) url() string { return "nats://127.0.0.1:" + strconv.Itoa(f.opts.Port) }

// queued reports how many messages the relay's stream holds.
func (f *natsFixture) queued() uint64 {
	f.t.Helper()
	nc, err := nats.Connect(f.url())
	if err != nil {
		f.t.Fatalf("connect: %v", err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	stream, err := js.Stream(context.Background(), "FORMS_RELAY")
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return 0
	}
	if err != nil {
		f.t.Fatalf("stream: %v", err)
	}
	info, err := stream.Info(context.Background())
	if err != nil {
		f.t.Fatalf("stream info: %v", err)
	}
	return info.State.Msgs
}

// busServer builds a relay that delivers through the fixture's NATS, on the
// given store, with one recorder destination, "chat". Building a second one
// on the same store is a restart of the relay.
func busServer(t *testing.T, f *natsFixture, store *Store, dest Destination) *Server {
	t.Helper()
	cfg := testConfig(t)
	cfg.NATSURL, cfg.NATSStream, cfg.NATSSubject = f.url(), "FORMS_RELAY", "forms.deliver"
	nc, err := connectNATS(cfg.NATSURL, quiet)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := newServer(cfg, store, map[string]Destination{"chat": dest}, nc, quiet)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	// Tests cannot wait out the production backoff.
	s.bus.backoff = func(int) time.Duration { return 50 * time.Millisecond }
	return s
}

// running runs the server until the returned stop function is called.
func running(s *Server) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func submit(t *testing.T, s *Server, name string) {
	t.Helper()
	rec := postForm(s, url.Values{"site": {"example"}, "name": {name}, "email": {"ada@example.com"}, "message": {name}},
		withOrigin(map[string]string{"Accept": "application/json"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("submit %s: status %d, body %s", name, rec.Code, rec.Body.String())
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second) // generous: CI runners are slow
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func outbox(t *testing.T, store *Store) OutboxStat {
	t.Helper()
	stats, err := store.OutboxStats()
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if len(stats) == 0 {
		return OutboxStat{}
	}
	return stats[0]
}

func TestBusDeliversThroughJetStream(t *testing.T) {
	f := newNATSFixture(t)
	store, dest := openTestStore(t), &recorder{}
	s := busServer(t, f, store, dest)
	defer running(s)()

	submit(t, s, "Ada")
	eventually(t, "delivery", func() bool { return len(dest.deliveries()) == 1 })
	got := dest.deliveries()[0]
	if got.Submission.Value("name") != "Ada" || got.Kind != KindSubmission || got.Submission.EventID == "" {
		t.Fatalf("delivered %+v", got)
	}
	// Acknowledged, so gone from the work queue and closed in the record.
	eventually(t, "the stream to empty", func() bool { return f.queued() == 0 })
	if st := outbox(t, store); st.Pending != 0 || st.Failed != 0 {
		t.Fatalf("outbox = %+v, want empty", st)
	}
}

// NATS being down must not cost a submission: the visitor is still answered
// from the SQLite commit, and the delivery is made once NATS is back.
func TestBusOutageDelaysButDoesNotLoseSubmissions(t *testing.T) {
	f := newNATSFixture(t)
	store, dest := openTestStore(t), &recorder{}
	f.stop()

	s := busServer(t, f, store, dest)
	defer running(s)()
	submit(t, s, "Ada") // answered 200 with NATS down

	time.Sleep(200 * time.Millisecond)
	if n := len(dest.deliveries()); n != 0 {
		t.Fatalf("%d deliveries with NATS down", n)
	}
	if st := outbox(t, store); st.Pending != 1 {
		t.Fatalf("outbox = %+v, want the delivery waiting", st)
	}

	f.start()
	// The outbox retries its publish on the production schedule; stand in for
	// the passage of that time.
	eventually(t, "delivery after NATS returned", func() bool {
		forceDue(t, store)
		s.dispatcher.Wake("chat")
		return len(dest.deliveries()) == 1
	})
	eventually(t, "the record to close", func() bool { return outbox(t, store) == OutboxStat{} })
}

// forceDue makes every pending delivery due now, standing in for the passage
// of the outbox's backoff.
func forceDue(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE deliveries SET next_attempt_at = 0 WHERE status = 'pending'`); err != nil {
		t.Fatal(err)
	}
}

// A destination that fails is tried again by JetStream redelivery, and a relay
// restart in between changes nothing: the queue is not in the relay.
func TestBusRedeliversAcrossFailuresAndRelayRestart(t *testing.T) {
	f := newNATSFixture(t)
	store := openTestStore(t)
	dest := &recorder{fail: func(attempt int) error {
		if attempt <= 2 {
			return errors.New("connection refused")
		}
		return nil
	}}

	first := busServer(t, f, store, dest)
	stop := running(first)
	submit(t, first, "Ada")
	eventually(t, "the first failed attempt", func() bool { return len(dest.deliveries()) >= 1 })
	stop()
	if st := outbox(t, store); st.Pending != 1 {
		t.Fatalf("outbox after the relay stopped = %+v, want the delivery still owed", st)
	}

	second := busServer(t, f, store, dest)
	defer running(second)()
	eventually(t, "delivery after restart", func() bool { return outbox(t, store).Pending == 0 })
	got := dest.deliveries()
	if len(got) != 3 || got[2].Submission.Value("name") != "Ada" {
		t.Fatalf("%d attempts, want 3 ending in success", len(got))
	}
	eventually(t, "the stream to empty", func() bool { return f.queued() == 0 })
}

// A rejected delivery is recorded as failed and leaves the queue; requeue puts
// it back through JetStream as a new message.
func TestBusRejectedDeliveryFailsUntilRequeued(t *testing.T) {
	f := newNATSFixture(t)
	store := openTestStore(t)
	dest := &recorder{fail: func(attempt int) error {
		if attempt == 1 {
			return &DeliveryError{Err: errors.New("destination returned 401"), Permanent: true}
		}
		return nil
	}}
	s := busServer(t, f, store, dest)
	defer running(s)()

	submit(t, s, "Ada")
	eventually(t, "the delivery to fail", func() bool { return outbox(t, store).Failed == 1 })
	eventually(t, "the stream to empty", func() bool { return f.queued() == 0 })
	time.Sleep(200 * time.Millisecond)
	if n := len(dest.deliveries()); n != 1 {
		t.Fatalf("a rejected delivery was attempted %d times", n)
	}

	if n, err := store.Requeue("chat", false); err != nil || n != 1 {
		t.Fatalf("Requeue = %d, %v", n, err)
	}
	s.dispatcher.Wake("chat")
	eventually(t, "delivery after requeue", func() bool { return len(dest.deliveries()) == 2 && outbox(t, store) == OutboxStat{} })
}

// Two relays pointed at one stream must not destroy each other's messages.
func TestBusLeavesAnotherRelaysMessagesAlone(t *testing.T) {
	f := newNATSFixture(t)
	ours, theirs := openTestStore(t), openTestStore(t)
	down := &recorder{fail: func(int) error { return errors.New("connection refused") }}

	// "Their" relay queues a delivery and stops before making it.
	other := busServer(t, f, theirs, down)
	stop := running(other)
	submit(t, other, "Theirs")
	eventually(t, "their delivery to be queued", func() bool { return len(down.deliveries()) >= 1 })
	stop()

	// "Our" relay, with a different database, sees that message.
	dest := &recorder{}
	s := busServer(t, f, ours, dest)
	stop = running(s)
	time.Sleep(500 * time.Millisecond)
	stop()
	if n := len(dest.deliveries()); n != 0 {
		t.Fatalf("delivered %d of another relay's messages", n)
	}
	if n := f.queued(); n != 1 {
		t.Fatalf("stream holds %d messages, want the other relay's 1 left in place", n)
	}
}

// A stream that can expire or cap messages would lose deliveries silently, so
// the relay refuses to use it rather than publish into it.
func TestBusRefusesStreamThatCanDiscard(t *testing.T) {
	f := newNATSFixture(t)
	nc, _ := nats.Connect(f.url())
	js, _ := jetstream.New(nc)
	if _, err := js.CreateStream(context.Background(), jetstream.StreamConfig{
		Name: "FORMS_RELAY", Subjects: []string{"forms.deliver.>"}, Retention: jetstream.WorkQueuePolicy, MaxAge: time.Hour,
	}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
	nc.Close()

	store, dest := openTestStore(t), &recorder{}
	s := busServer(t, f, store, dest)
	defer running(s)()
	submit(t, s, "Ada")
	time.Sleep(500 * time.Millisecond)
	if n := f.queued(); n != 0 {
		t.Fatalf("published %d messages into a stream that expires them", n)
	}
	if st := outbox(t, store); st.Pending != 1 || len(dest.deliveries()) != 0 {
		t.Fatalf("outbox = %+v, deliveries = %d; want the delivery held in the outbox", st, len(dest.deliveries()))
	}
}

// If the stream is lost with deliveries in it, requeue -queued publishes them
// again from the record.
func TestBusRequeueQueuedRecoversLostStream(t *testing.T) {
	f := newNATSFixture(t)
	store := openTestStore(t)
	down := &recorder{fail: func(int) error { return errors.New("connection refused") }}
	first := busServer(t, f, store, down)
	stop := running(first)
	submit(t, first, "Ada")
	eventually(t, "an attempt", func() bool { return len(down.deliveries()) >= 1 })
	stop()

	nc, _ := nats.Connect(f.url())
	js, _ := jetstream.New(nc)
	if err := js.DeleteStream(context.Background(), "FORMS_RELAY"); err != nil {
		t.Fatalf("delete stream: %v", err)
	}
	nc.Close()

	up := &recorder{}
	second := busServer(t, f, store, up)
	defer running(second)()
	time.Sleep(300 * time.Millisecond)
	if n := len(up.deliveries()); n != 0 {
		t.Fatalf("%d deliveries from an empty stream", n)
	}
	if n, err := store.Requeue("", true); err != nil || n != 1 {
		t.Fatalf("Requeue(queued) = %d, %v", n, err)
	}
	second.dispatcher.Wake("chat")
	eventually(t, "delivery after requeue", func() bool { return len(up.deliveries()) == 1 })
}
