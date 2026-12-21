package forms

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Delivery policy. A failed attempt is retried after retryBase, doubling up to
// retryMax, until the delivery is giveUpAfter old; then it is marked failed
// and waits for an operator to requeue it.
const (
	retryBase   = 5 * time.Second
	retryMax    = 15 * time.Minute
	giveUpAfter = 72 * time.Hour
	// maxPause caps how long a destination can ask to be left alone, so a
	// nonsense Retry-After cannot park its queue beyond the give-up deadline.
	maxPause       = time.Hour
	attemptTimeout = 10 * time.Second
	dueBatch       = 16
	// idlePoll bounds how long a worker sleeps with nothing due, so a row
	// written by another process (the requeue command) is picked up.
	idlePoll = 30 * time.Second
)

// Dispatcher drains the outbox: one worker per destination delivers its
// pending rows in order of due time, so a slow or failing destination never
// delays another.
type Dispatcher struct {
	store   *Store
	dests   map[string]Destination
	metrics *metrics
	log     *slog.Logger
	wake    map[string]chan struct{}
	now     func() time.Time
	// handoff is set when the destinations are JetStream publishers: a
	// success then means queued for the destination's consumer, not delivered.
	handoff bool
	// writeFailures counts consecutive failures to record a result.
	writeFailures atomic.Int32
}

func newDispatcher(store *Store, dests map[string]Destination, m *metrics, log *slog.Logger) *Dispatcher {
	d := &Dispatcher{
		store: store, dests: dests, metrics: m, log: log,
		wake: make(map[string]chan struct{}, len(dests)),
		now:  time.Now,
	}
	for name := range dests {
		d.wake[name] = make(chan struct{}, 1)
	}
	return d
}

// Run delivers until ctx is cancelled, then waits for in-flight attempts to
// stop. An attempt interrupted by shutdown is not counted; its delivery stays
// pending and is made again on the next start.
func (d *Dispatcher) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for name, dest := range d.dests {
		wg.Go(func() { d.work(ctx, name, dest) })
	}
	wg.Wait()
}

// Wake tells the named destinations' workers that new deliveries are due.
func (d *Dispatcher) Wake(names ...string) {
	for _, name := range names {
		if ch, ok := d.wake[name]; ok {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func (d *Dispatcher) work(ctx context.Context, name string, dest Destination) {
	log := d.log.With("destination", name)
	for ctx.Err() == nil {
		batch, err := d.store.Due(name, dueBatch)
		if err != nil {
			log.Error("read outbox", "err", err)
			d.sleep(ctx, nil, retryBase)
			continue
		}
		pause := time.Duration(0)
		for _, delivery := range batch {
			if pause = d.attempt(ctx, log, dest, delivery); pause > 0 || ctx.Err() != nil {
				break
			}
		}
		switch {
		case pause > 0:
			// The destination asked every sender to wait, so stop the whole
			// queue rather than spend the rest of the batch on 429s.
			d.sleep(ctx, nil, pause)
		case len(batch) < dueBatch:
			d.sleep(ctx, d.wake[name], d.untilNextDue(name))
		}
	}
}

// attempt makes one delivery and records the result. It returns how long to
// leave the destination alone: the wait it asked for, or a short one if the
// result could not be written.
func (d *Dispatcher) attempt(ctx context.Context, log *slog.Logger, dest Destination, delivery Delivery) time.Duration {
	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	err := dest.Deliver(attemptCtx, delivery)
	cancel()

	log = log.With("event", delivery.Submission.EventID, "site", delivery.Submission.Site, "attempt", delivery.Attempts+1)
	if err == nil && d.handoff {
		return d.record(log, d.store.MarkQueued(delivery.ID))
	}
	if err == nil {
		d.metrics.recordNotification(delivery.Destination, resultSent)
		log.Info("delivered", "kind", delivery.Kind)
		return d.record(log, d.store.MarkDelivered(delivery.ID))
	}
	if ctx.Err() != nil {
		return 0 // shutting down; the row stays pending
	}

	var de *DeliveryError
	errors.As(err, &de)
	age := d.now().Sub(delivery.CreatedAt)
	var pause time.Duration
	switch {
	case de != nil && de.Permanent:
		d.metrics.recordNotification(delivery.Destination, resultFailed)
		log.Error("delivery rejected; not retrying", "err", err)
		pause = d.record(log, d.store.MarkFailed(delivery.ID, err.Error()))
	case age >= giveUpAfter:
		d.metrics.recordNotification(delivery.Destination, resultFailed)
		log.Error("delivery abandoned", "err", err, "age", age.Round(time.Second))
		pause = d.record(log, d.store.MarkFailed(delivery.ID, err.Error()))
	default:
		wait := backoff(delivery.Attempts)
		if de != nil {
			wait = max(wait, min(de.RetryAfter, maxPause))
		}
		d.metrics.recordNotification(delivery.Destination, resultRetried)
		log.Warn("delivery failed; will retry", "err", err, "retry_in", wait.Round(time.Second))
		pause = d.record(log, d.store.MarkRetry(delivery.ID, d.now().Add(wait), err.Error()))
	}
	if de != nil {
		pause = max(pause, min(de.RetryAfter, maxPause))
	}
	return pause
}

// record reports a failure to write a delivery's result. The row then stays
// pending and is attempted again, which is the safe direction: a duplicate
// notification rather than a lost one. The pause it returns grows while writes
// keep failing, so a database that cannot be written to (a full disk) does not
// turn into a stream of repeats at the destination.
func (d *Dispatcher) record(log *slog.Logger, err error) time.Duration {
	if err == nil {
		d.writeFailures.Store(0)
		return 0
	}
	log.Error("write delivery result", "err", err)
	return backoff(int(d.writeFailures.Add(1)))
}

// backoff is the wait after the given number of earlier failed attempts.
func backoff(failures int) time.Duration {
	wait := retryBase
	for range failures {
		if wait *= 2; wait >= retryMax {
			return retryMax
		}
	}
	return wait
}

func (d *Dispatcher) untilNextDue(name string) time.Duration {
	at, ok, err := d.store.NextDue(name)
	if err != nil || !ok {
		return idlePoll
	}
	return min(max(at.Sub(d.now()), 0), idlePoll)
}

// sleep waits for the duration, shutdown, or a signal on wake. A nil wake
// channel never fires, which is how a pause the destination asked for is kept.
func (d *Dispatcher) sleep(ctx context.Context, wake <-chan struct{}, wait time.Duration) {
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-wake:
	}
}
