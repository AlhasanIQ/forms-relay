package forms

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// bus carries deliveries through NATS JetStream.
//
// The outbox still decides what is owed and when the visitor may be answered;
// with a bus, its workers publish each delivery to <subject>.<destination>
// instead of making it. A durable consumer per destination then makes the
// delivery and acknowledges the message only when the destination has taken
// it. Redelivery, backoff and the queue itself live in JetStream, so they
// survive this process and can be inspected with the nats CLI. SQLite remains
// the record of what was delivered and what was given up on.
//
// NATS being down delays deliveries and never refuses a submission: the
// publish is itself an outbox step, retried until JetStream acknowledges it.
type bus struct {
	nc      *nats.Conn
	js      jetstream.JetStream
	stream  string
	subject string
	store   *Store
	dests   map[string]Destination
	metrics *metrics
	log     *slog.Logger
	now     func() time.Time
	backoff func(failures int) time.Duration
	// ready is set once the stream has been found fit to hold deliveries.
	ready atomic.Bool
	// writeFailures counts consecutive failures to record a result.
	writeFailures atomic.Int32
}

// Message headers, beside the CloudEvents ce-* ones.
const (
	headerDelivery = "Forms-Relay-Delivery" // outbox row id
	headerKind     = "Forms-Relay-Kind"
)

// ackWait is how long JetStream waits for a consumer to settle a message
// before offering it again. It must exceed attemptTimeout.
const ackWait = 3 * attemptTimeout

// foreignDelay is how long a message that belongs to another relay is put
// aside for.
const foreignDelay = time.Minute

// connectNATS connects in the background: the relay starts, and keeps
// accepting submissions into its outbox, whether or not NATS is reachable.
func connectNATS(url string, log *slog.Logger) (*nats.Conn, error) {
	return nats.Connect(url,
		nats.Name("forms-relay"),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			log.Warn("nats disconnected; deliveries wait in the outbox", "err", err)
		}),
		nats.ReconnectHandler(func(*nats.Conn) { log.Info("nats reconnected") }),
	)
}

func newBus(nc *nats.Conn, stream, subject string, store *Store, dests map[string]Destination, m *metrics, log *slog.Logger) (*bus, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, err
	}
	return &bus{
		nc: nc, js: js, stream: stream, subject: subject,
		store: store, dests: dests, metrics: m, log: log,
		now: time.Now, backoff: backoff,
	}, nil
}

// Close drops the connection. Unsettled messages are offered again.
func (b *bus) Close() { b.nc.Close() }

// publishers returns, for each destination, the outbox step that hands its
// deliveries to JetStream.
func (b *bus) publishers() map[string]Destination {
	out := make(map[string]Destination, len(b.dests))
	for name := range b.dests {
		out[name] = busPublisher{b}
	}
	return out
}

type busPublisher struct{ b *bus }

// Deliver publishes the delivery as a binary-mode CloudEvent and returns once
// JetStream has stored it. The message id names this publication of this
// delivery, so a publish repeated because its acknowledgement was lost is
// stored once, while a requeue (which restarts CreatedAt) is a new message.
func (p busPublisher) Deliver(ctx context.Context, d Delivery) error {
	sub := d.Submission
	m := nats.NewMsg(p.b.subject + "." + d.Destination)
	m.Data = mustJSON(newSubmissionData(sub))
	m.Header.Set("ce-specversion", ceSpecVersion)
	m.Header.Set("ce-id", sub.EventID)
	m.Header.Set("ce-source", ceSource(sub))
	m.Header.Set("ce-type", ceType)
	m.Header.Set("ce-time", sub.CreatedAt.UTC().Format(time.RFC3339))
	m.Header.Set("content-type", "application/json")
	m.Header.Set(headerDelivery, strconv.FormatInt(d.ID, 10))
	m.Header.Set(headerKind, string(d.Kind))
	// Never publish into a stream that has not been checked: one that
	// expires or caps its messages would drop deliveries behind our back.
	if !p.b.ready.Load() {
		if _, err := p.b.ensureStream(ctx); err != nil {
			return err
		}
	}
	id := jetstream.WithMsgID(fmt.Sprintf("%s/%s/%d", sub.EventID, d.Destination, d.CreatedAt.UnixMilli()))
	_, err := p.b.js.PublishMsg(ctx, m, id)
	if errors.Is(err, jetstream.ErrNoStreamResponse) {
		p.b.ready.Store(false) // the stream is gone; look again next time
	}
	return err
}

// Run consumes until ctx is cancelled: one worker per destination, so a slow
// or failing destination never delays another.
func (b *bus) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for name, dest := range b.dests {
		wg.Go(func() { b.consume(ctx, name, dest) })
	}
	wg.Wait()
}

func (b *bus) consume(ctx context.Context, name string, dest Destination) {
	log := b.log.With("destination", name)
	var cons jetstream.Consumer
	for ctx.Err() == nil {
		if cons == nil {
			var err error
			if cons, err = b.consumer(ctx, name); err != nil {
				if ctx.Err() == nil {
					log.Warn("jetstream consumer not ready", "err", err)
				}
				sleep(ctx, retryBase)
				continue
			}
		}
		msg, err := cons.Next(jetstream.FetchMaxWait(2 * time.Second))
		switch {
		case errors.Is(err, nats.ErrTimeout):
			continue // nothing queued
		case err != nil:
			// The consumer or the stream may be gone; look them up again.
			log.Warn("jetstream fetch", "err", err)
			cons = nil
			sleep(ctx, retryBase)
			continue
		}
		sleep(ctx, b.handle(ctx, log, dest, msg))
	}
}

// ensureStream returns the stream, creating it if it does not exist. An
// existing stream is used only if it keeps every message until a consumer
// acknowledges it; one that expires, caps or drops messages is refused, since
// a delivery lost from it would wait in the database for ever.
func (b *bus) ensureStream(ctx context.Context) (jetstream.Stream, error) {
	stream, err := b.js.Stream(ctx, b.stream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		stream, err = b.js.CreateStream(ctx, jetstream.StreamConfig{
			Name:        b.stream,
			Description: "forms-relay deliveries awaiting their destination",
			Subjects:    []string{b.subject + ".>"},
			// A delivery leaves the stream when its consumer acknowledges it.
			Retention: jetstream.WorkQueuePolicy,
			Storage:   jetstream.FileStorage,
		})
		if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			stream, err = b.js.Stream(ctx, b.stream) // another worker won the race
		}
	}
	if err != nil {
		return nil, fmt.Errorf("stream %s: %w", b.stream, err)
	}
	c := stream.CachedInfo().Config
	if c.Retention != jetstream.WorkQueuePolicy || c.MaxAge != 0 || c.MaxMsgs > 0 || c.MaxBytes > 0 || c.MaxMsgsPerSubject > 0 {
		return nil, fmt.Errorf("stream %s exists with settings that can discard deliveries: it must use work-queue retention with no age, message or size limit", b.stream)
	}
	b.ready.Store(true)
	return stream, nil
}

// consumer returns the destination's durable consumer, creating it and the
// stream if they do not exist.
func (b *bus) consumer(ctx context.Context, name string) (jetstream.Consumer, error) {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	stream, err := b.ensureStream(ctx)
	if err != nil {
		return nil, err
	}
	return stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       "forms-relay-" + name,
		FilterSubject: b.subject + "." + name,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       ackWait,
		MaxDeliver:    -1, // giving up is decided here, by age, not by count
	})
}

// handle makes the delivery a message stands for and settles the message. It
// returns how long to leave the destination alone.
func (b *bus) handle(ctx context.Context, log *slog.Logger, dest Destination, msg jetstream.Msg) time.Duration {
	id, _ := strconv.ParseInt(msg.Headers().Get(headerDelivery), 10, 64)
	delivery, found, err := b.store.Delivery(id)
	switch {
	case err != nil:
		log.Error("read delivery", "delivery", id, "err", err)
		b.settle(log, msg.NakWithDelay(retryBase))
		return retryBase
	case !found || delivery.Submission.EventID != msg.Headers().Get("ce-id"):
		// Not ours: another relay is publishing to this stream, or this
		// database was replaced. The message is left alone, because deleting
		// it could cost that other relay a delivery.
		log.Error("message is not for this database; give each relay its own FORMS_NATS_STREAM and FORMS_NATS_SUBJECT",
			"delivery", id, "event", msg.Headers().Get("ce-id"))
		b.settle(log, msg.NakWithDelay(foreignDelay))
		return 0
	case delivery.Status == StatusDelivered || delivery.Status == StatusFailed:
		// A second copy of a delivery that is already finished.
		b.settle(log, msg.Term())
		return 0
	}
	// A pending delivery is as deliverable as a queued one: JetStream can hand
	// the message over before the publisher has recorded that it took it.
	log = log.With("event", delivery.Submission.EventID, "site", delivery.Submission.Site)
	failures := 0
	if meta, err := msg.Metadata(); err == nil {
		failures = int(meta.NumDelivered) - 1
	}

	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	err = dest.Deliver(attemptCtx, delivery)
	cancel()

	if err == nil {
		if wait := b.recorded(log, b.store.MarkDelivered(id)); wait > 0 {
			// Unrecorded, so unacknowledged: JetStream offers it again, and
			// the destination may see it twice. That is the safe direction.
			b.settle(log, msg.NakWithDelay(wait))
			return wait
		}
		b.settle(log, msg.Ack())
		b.metrics.recordNotification(delivery.Destination, resultSent)
		log.Info("delivered", "kind", delivery.Kind, "attempt", failures+1)
		return 0
	}
	if ctx.Err() != nil {
		// Shutting down mid-attempt. Hand the message straight back, so the
		// next start gets it at once instead of after ackWait.
		b.settle(log, msg.Nak())
		return 0
	}

	var de *DeliveryError
	errors.As(err, &de)
	age := b.now().Sub(delivery.CreatedAt)
	if (de != nil && de.Permanent) || age >= giveUpAfter {
		if wait := b.recorded(log, b.store.MarkFailed(id, err.Error())); wait > 0 {
			b.settle(log, msg.NakWithDelay(wait))
			return wait
		}
		b.settle(log, msg.Term())
		b.metrics.recordNotification(delivery.Destination, resultFailed)
		log.Error("delivery given up on", "err", err, "age", age.Round(time.Second))
		return 0
	}

	wait, pause := b.backoff(failures), time.Duration(0)
	if de != nil {
		pause = min(de.RetryAfter, maxPause)
		wait = max(wait, pause)
	}
	if err := b.store.MarkRetry(id, b.now().Add(wait), err.Error()); err != nil {
		log.Error("write delivery result", "err", err)
	}
	b.settle(log, msg.NakWithDelay(wait))
	b.metrics.recordNotification(delivery.Destination, resultRetried)
	log.Warn("delivery failed; will retry", "err", err, "retry_in", wait.Round(time.Second))
	return pause
}

// recorded reports a failure to write a delivery's result, and how long to
// wait before the delivery is made again because of it. The wait grows while
// writes keep failing, so a database that cannot be written to (a full disk)
// does not turn into a stream of repeats at the destination.
func (b *bus) recorded(log *slog.Logger, err error) time.Duration {
	if err == nil {
		b.writeFailures.Store(0)
		return 0
	}
	log.Error("write delivery result", "err", err)
	return backoff(int(b.writeFailures.Add(1)))
}

// settle reports a failure to acknowledge. JetStream then offers the message
// again after ackWait, and handle finds the delivery in whatever state the
// database recorded.
func (b *bus) settle(log *slog.Logger, err error) {
	if err != nil {
		log.Warn("settle jetstream message", "err", err)
	}
}

// sleep waits for the duration or shutdown.
func sleep(ctx context.Context, wait time.Duration) {
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
