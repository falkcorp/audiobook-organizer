// file: core/outbox/relay.go
// guid: 77b6d1de-9cf2-4c52-8f0b-7e9a5c2b6d11

package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/internal/outboxstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/codec"
	"github.com/falkcorp/mediacore/tasks"
)

// Limits that bound what one pass of the relay holds in memory or spends.
const (
	intakeChunkRows     = 256     // intake rows sequenced per batch
	intakeChunkBytes    = 1 << 20 // payload bytes per intake batch
	intakeChunksPerLoop = 8       // chunks per topic before delivery gets its turn
	prefetchRows        = 32      // messages read ahead for one (consumer, partition)
	passMaxMessages     = 256     // messages one pair delivers per pass
	passBudget          = 2 * time.Second
	stopRetryEvery      = 30 * time.Second // a topic or pair stopped on an unreadable row is looked at again
	cursorRetryEvery    = 5 * time.Second  // a consumer whose cursors could not be created is tried again
	statusEvery         = 15 * time.Second
	settleAttempts      = 5
)

// relay is one relay run's working state. Only the run's goroutine and the
// pair workers it starts touch it; mu guards what they share.
type relay struct {
	o    *Outbox
	rc   *tasks.RC
	log  *slog.Logger
	cfg  Config
	regs []*consumerReg

	mu        sync.Mutex
	idle      map[outboxstore.Pair]uint64    // pair -> the topic's high-water it was drained at
	blocked   map[outboxstore.Pair]time.Time // ordered pair -> when its head message's retry is due (skipped until then)
	retries   map[outboxstore.Pair]time.Time // unordered pair -> its earliest retry (a wake-up, never a skip)
	pairStop  map[outboxstore.Pair]time.Time // pair -> when it stopped on an unreadable row
	topicStop map[string]time.Time
	partStop  map[string]bool // topics stopped because their partition count changed
	epoch     uint64          // Outbox.opsEpoch the idle and blocked maps were built under

	inited map[string]bool
	// cursorWait is when a consumer whose cursors could not be created is tried
	// again; touched by the run's goroutine only.
	cursorWait map[string]time.Time
	fast       []time.Duration
	lastSwp    time.Time
	lastStat   time.Time
	sequenced  atomic.Int64
	moved      atomic.Int64 // sequenced + delivered, for the loop's "busy" test
	stopErr    error
}

// relayBody is the run of core.outbox.relay (05-events §5E.5.3): it sequences
// intake, delivers to every consumer, sweeps retention and reports health,
// until relay_rotate has passed, then succeeds. Everything durable it writes
// is a batch that went through the run's fenced writer, and every state it
// changes carries its own guard, so a zombie run can only fail its commits,
// with one deliberate exception: the settle of a message whose handler already
// returned (settleAck, settleFail) commits on settleCtx, past the run's cancel,
// and settleCtx says why nothing can be writing beside it.
func (o *Outbox) relayBody(rc *tasks.RC, _ struct{}) (struct{}, error) {
	ctx := rc.Context()
	if rc.Mode() != tasks.ModeLive {
		rc.Progress().Note("the relay delivers in Live mode only; this run did nothing")
		rc.SuccessSummary("preview only, no messages delivered")
		return struct{}{}, nil
	}
	cfg := o.config()
	if !cfg.RelayEnabled {
		o.health.setDisabled(true)
		o.health.report(o.now())
		rc.Progress().Note("core.outbox.relay_enabled is false")
		rc.SuccessSummary("message relay disabled")
		return struct{}{}, nil
	}
	o.running.Store(true)
	defer o.running.Store(false)

	r := &relay{
		o: o, rc: rc, log: rc.Log(), cfg: cfg, regs: o.consumers(),
		idle: map[outboxstore.Pair]uint64{}, blocked: map[outboxstore.Pair]time.Time{}, retries: map[outboxstore.Pair]time.Time{},
		pairStop: map[outboxstore.Pair]time.Time{}, topicStop: map[string]time.Time{},
		partStop: map[string]bool{}, cursorWait: map[string]time.Time{},
		inited: map[string]bool{}, epoch: o.opsEpoch.Load(),
	}
	o.health.setDisabled(false)
	deadline := o.now().Add(min(cfg.RelayRotate, tasks.MaxTimeout-relayTimeoutSlack))
	for {
		if err := ctx.Err(); err != nil {
			return struct{}{}, context.Cause(ctx)
		}
		r.cfg = o.config()
		if !r.cfg.RelayEnabled {
			o.health.setDisabled(true)
			o.health.report(o.now())
			rc.SuccessSummary("message relay stopped after being disabled")
			return struct{}{}, nil
		}
		o.health.setDisabled(false)
		rc.Progress().Tick()
		// The dead-letter counters are built here, before any delivery of the
		// loop, on the run's own context: building them scans every stored letter
		// once, which a settle (5 seconds, once per message) must never be the
		// place to do. A failure is logged, shown as a stopped "dead_counters"
		// subject and retried at the top of the next loop. It does not hold up
		// delivery: a dead letter is written either way, because a counter that
		// is behind the letters is what RepairDeadCounts exists to correct (its
		// precondition sees the settle's write), while a letter refused for want
		// of a counter would redeliver forever and block its pair.
		if err := o.healDeadCounts(ctx); err != nil {
			r.fault("building the dead-letter counters", err)
		}
		r.syncEpoch()
		before := r.moved.Load()
		r.ensureCursors(ctx)
		r.intakeAll(ctx)
		r.deliverAll(ctx)
		r.maintain(ctx)
		if err := r.stopCause(); err != nil {
			return struct{}{}, err
		}
		if !o.now().Before(deadline) {
			rc.SuccessSummary(r.summary())
			return struct{}{}, nil
		}
		r.wait(ctx, deadline, r.moved.Load() != before)
	}
}

// gate runs fn as one write of the run, through its fenced writer: a canceled,
// abandoned or timed-out run refuses it with tasks.ErrFenced, which ends the
// relay. A run without a writer (a unit test's host) runs fn as it is.
func (r *relay) gate(ctx context.Context, name, subject string, fn func(ctx context.Context) error) error {
	w := r.rc.Writer()
	if w == nil {
		return fn(ctx)
	}
	err := w.Do(ctx, tasks.Write{Name: name, Resource: tasks.Res("core", "outbox"), Subject: tasks.Res("core", "outbox")},
		func(ctx context.Context) ([]tasks.Change, error) { return nil, fn(ctx) })
	if errors.Is(err, tasks.ErrFenced) || errors.Is(err, tasks.ErrPreview) {
		r.setStop(err)
	}
	return err
}

func (r *relay) setStop(err error) {
	r.mu.Lock()
	if r.stopErr == nil {
		r.stopErr = err
	}
	r.mu.Unlock()
}

func (r *relay) stopped() bool { return r.stopCause() != nil }

// stopping is whether the run is ending: its context is done or a pair worker
// recorded a stop. fault and lostSettle share it so that a stop silences one
// exactly when it triggers the other.
func (r *relay) stopping() bool { return r.rc.Context().Err() != nil || r.stopped() }

// stopCause is the error that ended the run, or nil while it goes on; mu guards
// it because the pair workers set it.
func (r *relay) stopCause() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopErr
}

// syncEpoch forgets what the relay believed about idle and blocked pairs when
// an operator action (retry, discard, purge) changed the stores under it.
func (r *relay) syncEpoch() {
	e := r.o.opsEpoch.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	if e != r.epoch {
		r.epoch = e
		clear(r.idle)
		clear(r.blocked)
		clear(r.retries)
	}
}

// wait sleeps until there may be something to do: a nudge, the next intake
// poll, the earliest retry or the rotation, and not at all after a loop that
// moved messages (drain first). A nudge is followed by two short rescans,
// because Stage nudges before its batch commits.
func (r *relay) wait(ctx context.Context, deadline time.Time, busy bool) {
	if busy {
		return
	}
	o := r.o
	d := r.cfg.IntakePoll
	if len(r.fast) > 0 {
		d, r.fast = min(d, r.fast[0]), r.fast[1:]
	}
	if at := r.earliestBlocked(); !at.IsZero() {
		d = min(d, at.Sub(o.now()))
	}
	d = min(d, deadline.Sub(o.now()))
	d = max(d, time.Millisecond)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-o.wake:
		r.fast = []time.Duration{10 * time.Millisecond, 100 * time.Millisecond}
	}
}

func (r *relay) earliestBlocked() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A time already past is "due, look again next loop", never a reason to
	// spin: only a future time shortens the wait.
	now := r.o.now()
	var at time.Time
	for _, m := range []map[outboxstore.Pair]time.Time{r.blocked, r.retries} {
		for _, t := range m {
			if t.After(now) && (at.IsZero() || t.Before(at)) {
				at = t
			}
		}
	}
	return at
}

// ---- cursors

// ensureCursors creates, in the run's first loop, the cursors of every
// registered consumer that has none: at the topic's high-water mark ("now"), or
// at zero with FromBeginning. It runs before the first intake scan, so a
// message sequenced afterwards is above every new cursor and none is missed.
//
// A consumer whose cursors cannot be created is left alone for
// cursorRetryEvery: the creation goes through the run's writer, which records
// an intent row (a synced write) and renews the run's holds whatever the
// function inside returns, so a failure retried every loop is a write per loop
// for as long as it lasts. A topic stopped on a partition-count change costs a
// read per loop instead, because the stamp is checked before the writer is
// entered.
func (r *relay) ensureCursors(ctx context.Context) {
	o := r.o
	for _, reg := range r.regs {
		if r.inited[reg.name] || ctx.Err() != nil || r.stopped() {
			continue
		}
		if at, ok := r.cursorWait[reg.name]; ok && o.now().Before(at) {
			continue
		}
		ti, err := o.topic(reg.topic)
		if err != nil {
			r.cursorWait[reg.name] = o.now().Add(cursorRetryEvery)
			r.log.Error("outbox: consumer's topic is unusable", slog.String("consumer", reg.name), slog.Any("err", err))
			continue
		}
		// Not through partStop: that flag is what this call sets, and a guard on
		// it would hold the stop after the stamp came right again. The stamp is
		// read every loop, a read being cheap where the gate below is a write.
		if hi, found, rerr := o.store.ReadHigh(ctx, ti.name); rerr == nil && !r.partitionsOK(ti, hi, found) {
			continue
		}
		err = r.gate(ctx, "outbox.cursors", reg.name, func(ctx context.Context) error {
			return storage.RetryOnConflict(ctx, settleAttempts, func(ctx context.Context) (err error) {
				b := o.store.OpenBatch()
				defer closeBatch(b, &err)
				n, err := o.store.StageCursorInit(ctx, b, reg.name, ti.name, ti.partitions, reg.cfg.fromBeginning, o.now())
				if err != nil || n == 0 {
					return err
				}
				return b.Commit(ctx, storage.Sync)
			})
		})
		if errors.Is(err, outboxstore.ErrPartitionsChanged) {
			// The stamp changed between the read above and the refusal: stop the
			// topic now (or, if it matches after all, try again next loop).
			if hi, found, rerr := o.store.ReadHigh(ctx, ti.name); rerr == nil {
				r.partitionsOK(ti, hi, found)
			}
			continue
		}
		if err != nil {
			r.cursorWait[reg.name] = o.now().Add(cursorRetryEvery)
			r.fault("cursors of "+reg.name, err)
			continue
		}
		delete(r.cursorWait, reg.name)
		r.inited[reg.name] = true
	}
}

// ---- intake

// intakeAll sequences the intake rows of every topic that has some, one batch
// per chunk, topics independently: a topic that cannot be read stops alone.
func (r *relay) intakeAll(ctx context.Context) {
	o := r.o
	topics, err := o.store.IntakeTopics(ctx)
	if err != nil {
		r.fault("intake topics", err)
		return
	}
	for _, topic := range topics {
		if ctx.Err() != nil || r.stopped() {
			return
		}
		r.intakeTopic(ctx, topic)
	}
}

func (r *relay) intakeTopic(ctx context.Context, topic string) {
	o := r.o
	subject := "topic " + topic
	r.mu.Lock()
	since, isStopped := r.topicStop[topic]
	r.mu.Unlock()
	if isStopped && o.now().Sub(since) < stopRetryEvery {
		return
	}
	ti, err := o.topic(topic)
	if err != nil {
		// Intake of a topic nobody declares (a removed topic) stays where it is.
		r.stopTopic(topic, subject, "undeclared_topic", err)
		return
	}
	for range intakeChunksPerLoop {
		rows, _, scanErr := o.store.ScanIntake(ctx, topic, o.now(), intakeChunkRows, intakeChunkBytes)
		if len(rows) > 0 {
			if err := r.sequence(ctx, ti, rows); err != nil {
				r.intakeFault(ctx, topic, subject, err)
				return
			}
			r.sequenced.Add(int64(len(rows)))
			r.moved.Add(int64(len(rows)))
			r.rc.Progress().Tick()
		}
		if scanErr != nil {
			r.intakeFault(ctx, topic, subject, scanErr)
			return
		}
		if len(rows) < intakeChunkRows {
			break
		}
	}
	if isStopped {
		r.mu.Lock()
		if r.partStop[topic] {
			// A partition-count stop is partitionsOK's: it reads the stamp and
			// lifts the stop itself when the declaration matches again, and a scan
			// that found nothing to sequence says nothing about the stamp. Clearing
			// here would report the topic healthy until the next delivery pass
			// stopped it again, and log the stop a second time. Wait another
			// stopRetryEvery before looking at the intake again.
			r.topicStop[topic] = o.now()
			r.mu.Unlock()
			return
		}
		delete(r.topicStop, topic)
		r.mu.Unlock()
		o.health.clear(subject)
	}
}

// sequence commits one chunk: the intake rows become m/ rows with consecutive
// seqs, the intake rows are deleted, and seq/<topic> advances, all in one batch
// whose read of seq/<topic> is checked at commit.
func (r *relay) sequence(ctx context.Context, ti *topicInfo, rows []outboxstore.IntakeRow) error {
	o := r.o
	return r.gate(ctx, "outbox.intake", ti.name, func(ctx context.Context) (err error) {
		b := o.store.OpenBatch()
		defer closeBatch(b, &err)
		if _, err := o.store.StageSequence(ctx, b, ti.name, ti.partitions, rows); err != nil {
			return err
		}
		h := o.hooks.get()
		if h.beforeIntakeCommit != nil {
			h.beforeIntakeCommit(ti.name)
		}
		if err := b.Commit(ctx, storage.Sync); err != nil {
			return err
		}
		if h.afterIntakeCommit != nil {
			h.afterIntakeCommit(ti.name)
		}
		return nil
	})
}

// intakeFault decides what a failed intake means: a lost race is retried by
// the next loop (the rows are still there to be read again); a partition count
// that changed or a row of a newer build stops the topic, loudly, and nothing
// else.
func (r *relay) intakeFault(ctx context.Context, topic, subject string, err error) {
	switch {
	case ctx.Err() != nil || r.stopped():
	case errors.Is(err, storage.ErrConflict):
		r.log.Debug("outbox: intake lost a race; rescanning", slog.String("topic", topic))
	case errors.Is(err, outboxstore.ErrPartitionsChanged):
		if ti, terr := r.o.topic(topic); terr == nil {
			if hi, found, rerr := r.o.store.ReadHigh(ctx, topic); rerr == nil {
				r.partitionsOK(ti, hi, found)
				return
			}
		}
		r.stopTopic(topic, subject, "partitions_changed", err)
	case errors.Is(err, codec.ErrUnknownVersion):
		r.stopTopic(topic, subject, "unknown_version", err)
	case errors.Is(err, outboxstore.ErrCorruptRow):
		r.stopTopic(topic, subject, "corrupt_row", err)
	default:
		r.fault("intake of "+topic, err)
	}
}

func (r *relay) stopTopic(topic, subject, why string, err error) {
	r.mu.Lock()
	r.topicStop[topic] = r.o.now()
	r.mu.Unlock()
	if r.o.health.stop(subject, why) {
		r.log.Error("outbox: topic stopped; it is not skipped",
			append([]any{slog.String("topic", topic), slog.String("why", why)}, errAttrs(err)...)...)
	}
}

// ---- maintenance

// maintain sweeps retention every sweepEvery and refreshes the status gauges
// and the health component every o.statusEvery (statusEvery, unless a test set it).
func (r *relay) maintain(ctx context.Context) {
	o := r.o
	now := o.now()
	if now.Sub(r.lastSwp) >= o.sweepEvery {
		r.lastSwp = now
		if err := r.sweep(ctx); err != nil {
			r.fault("retention sweep", err)
		}
	}
	if now.Sub(r.lastStat) >= o.statusEvery {
		r.lastStat = now
		o.RefreshStatus(ctx)
	}
}

// RefreshStatus recomputes the status the gauges and core.outbox report. The
// relay calls it every 15 seconds. It is also the audit of the dead-letter
// counters: it checks them against the letters once per call, repairs a counter that is wrong (loudly),
// and builds the status from the counts it just published, so the gauges and
// the health component never carry two different readings of one refresh.
func (o *Outbox) RefreshStatus(ctx context.Context) { o.refreshStatus(ctx, true) }

// refreshStatus is RefreshStatus; without audit it takes the counters as they
// are (one that does not decode is still repaired).
func (o *Outbox) refreshStatus(ctx context.Context, audit bool) {
	dead, err := o.syncDead(ctx, audit)
	if err == nil {
		var st Status
		if st, err = o.status(ctx, dead); err == nil {
			o.inst.publish(&st)
			return
		}
	}
	// A failed Status is a partial one: publishing it would report the dead
	// letters and the stops it did not get to read as gone, so the last good
	// reading stands.
	if ctx.Err() == nil {
		o.faultLog(o.log, "status", err)
	}
}

// deadReading is one reading of the dead letters: the count per consumer, and
// what the reading could not use (counters that do not decode, keys that are
// no counter's or no letter's), named the way Status names a stopped row.
type deadReading struct {
	counts  map[string]int
	stopped []StoppedStatus
}

// The health subjects (and, for the two key families, the Topic of a
// StoppedStatus) of dead-letter rows that cannot be read: keys under dead/ that
// are no letter's, keys under deadn/ that are no counter's, and the counters
// failing to build at all.
const (
	deadKeysSubject        = "dead/"
	deadCounterKeysSubject = "deadn/"
	deadCountersSubject    = "dead_counters"
)

// readingOf builds the reading of one DeadTotals result, plus the keys under
// dead/ the last audit could not parse.
func (o *Outbox) readingOf(t outboxstore.DeadTotal) deadReading {
	rd := deadReading{counts: t.ByConsumer}
	for _, u := range t.Unreadable {
		cause, _ := rowCause(u.Err)
		pp, perr := strconv.Atoi(u.Shard)
		if perr != nil {
			pp = -1 // the shard of letters that do not decode: no partition, and not partition 0's entry
		}
		rd.stopped = append(rd.stopped, StoppedStatus{Topic: u.Topic, Consumer: u.Consumer, Partition: pp, Cause: cause})
	}
	if t.Unparseable > 0 {
		rd.stopped = append(rd.stopped, StoppedStatus{Topic: deadCounterKeysSubject, Cause: "corrupt_row"})
	}
	if o.deadBad.Load() > 0 {
		rd.stopped = append(rd.stopped, StoppedStatus{Topic: deadKeysSubject, Cause: "corrupt_row"})
	}
	return rd
}

// syncDead reads the dead-letter counts and reports them through the health
// component, and returns the reading. Every writer of that count (the relay's
// dead-lettering, an operator's retry or discard through changed, the periodic
// RefreshStatus) goes through here, and the counts are read inside deadMu: a
// recount that starts after another one published reads a store at least as
// new as the one that published, so the last publisher always holds the newest
// count. An in-memory increment after the commit could land after an operator
// had already removed the letter, and leave core.outbox Degraded until the
// next refresh.
//
// The counts are the deadn/ counters, one row per (consumer, topic, partition)
// that holds a letter, kept in the same batch as every letter written or
// removed: a recount costs the same whether the store holds ten letters or ten
// thousand, so dead-lettering a backlog is linear in its size. With audit it
// also counts the letters themselves (keys only, once) and, if the two
// disagree, calls RepairDeadCounts and logs what it changed. A disagreement
// seen here can be a writer caught between the two reads, which RepairDeadCounts
// (it reads one snapshot) finds nothing to repair; a repair is logged only when
// it changed a counter. A counter that does not decode forces the audit: it is
// derived data, and the repair rewrites it.
func (o *Outbox) syncDead(ctx context.Context, audit bool) (deadReading, error) {
	o.deadMu.Lock()
	defer o.deadMu.Unlock()
	if err := o.seedDeadCounts(ctx); err != nil {
		rd, uerr := o.unbuiltReading(ctx, err)
		if uerr == nil {
			o.health.setDead(rd.counts)
			o.health.report(o.now())
		}
		return rd, uerr
	}
	totals, err := o.store.DeadTotals(ctx)
	if err != nil {
		return deadReading{}, err
	}
	if len(totals.Unreadable) > 0 {
		audit = true
	}
	if audit {
		if totals, err = o.auditDeadCounts(ctx, totals); err != nil {
			return deadReading{}, err
		}
		if o.deadBad.Load() > 0 {
			o.health.stop(deadKeysSubject, "corrupt_row")
		} else {
			o.health.clear(deadKeysSubject)
		}
	}
	if totals.Unparseable > 0 {
		o.health.stop(deadCounterKeysSubject, "corrupt_row")
	} else {
		o.health.clear(deadCounterKeysSubject)
	}
	if h := o.hooks.get(); h.afterDeadRead != nil {
		h.afterDeadRead()
	}
	o.health.setDead(totals.ByConsumer)
	o.health.report(o.now())
	return o.readingOf(totals), nil
}

// auditDeadCounts compares the counters' totals with the letters' own (keys
// only), and repairs the counters if they differ or one does not decode. It
// records how many keys under dead/ are no letter's (deadBad), which neither
// the counters nor the repair can account for. deadMu is held.
func (o *Outbox) auditDeadCounts(ctx context.Context, totals outboxstore.DeadTotal) (outboxstore.DeadTotal, error) {
	letters, bad, err := o.store.DeadCounts(ctx)
	if err != nil {
		return totals, err
	}
	o.deadBad.Store(int64(bad))
	if len(totals.Unreadable) == 0 && sameCounts(totals.ByConsumer, letters) {
		return totals, nil
	}
	rep, err := o.store.RepairDeadCounts(ctx)
	if err != nil {
		return totals, err
	}
	o.logDeadFixes(rep.Fixes, false)
	return o.store.DeadTotals(ctx)
}

// seedDeadCounts builds the deadn/ counters from the dead letters once per
// process, before anything reads or changes one. A store written before the
// counters existed holds letters and no counters: the first start after the
// upgrade creates them. It is RepairDeadCounts, so it writes only a counter
// that is missing or wrong, once, in one batch; a crash between its read and its
// commit leaves nothing written and the next start does it again, and running
// it twice (two processes, a restart) changes nothing the second time. A build
// that fails is a stopped "dead_counters" subject in health until one succeeds;
// the relay writes dead letters meanwhile. deadMu must be held.
func (o *Outbox) seedDeadCounts(ctx context.Context) error {
	if o.deadSeeded.Load() {
		return nil
	}
	var err error
	if h := o.hooks.get(); h.seedDeadCounts != nil {
		err = h.seedDeadCounts()
	}
	var rep outboxstore.DeadCountRepair
	if err == nil {
		rep, err = o.store.RepairDeadCounts(ctx)
	}
	if err != nil {
		if ctx.Err() == nil {
			o.health.stop(deadCountersSubject, "counters_unbuilt")
		}
		return err
	}
	o.logDeadFixes(rep.Fixes, true)
	o.deadSeeded.Store(true)
	// Dead letters written while the build was failing were never counted for
	// health (their recount could not read counters that did not exist): publish
	// what the counters say now, rather than leave core.outbox Up until the next
	// refresh. A failure here is left to that refresh.
	if t, terr := o.store.DeadTotals(ctx); terr == nil {
		o.health.setDead(t.ByConsumer)
	}
	o.health.clear(deadCountersSubject)
	o.health.report(o.now())
	return nil
}

// ensureDeadCounts is seedDeadCounts for a caller that does not hold deadMu.
func (o *Outbox) ensureDeadCounts(ctx context.Context) error {
	if o.deadSeeded.Load() {
		return nil
	}
	o.deadMu.Lock()
	defer o.deadMu.Unlock()
	return o.seedDeadCounts(ctx)
}

// readDead is the dead letters by consumer from the counters, for the callers
// that do not publish them (Status, the operator paths): it builds the counters
// first if they are not built.
func (o *Outbox) readDead(ctx context.Context) (deadReading, error) {
	if err := o.ensureDeadCounts(ctx); err != nil {
		return o.unbuiltReading(ctx, err)
	}
	totals, err := o.store.DeadTotals(ctx)
	if err != nil {
		return deadReading{}, err
	}
	return o.readingOf(totals), nil
}

// unbuiltReading is the reading while the counters cannot be built (buildErr):
// the letters counted by their keys (one scan), and the stopped subject
// dead_counters, so Status and the gauges keep working and say why. A canceled
// context, or a scan that fails too, is an error.
func (o *Outbox) unbuiltReading(ctx context.Context, buildErr error) (deadReading, error) {
	if ctx.Err() != nil {
		return deadReading{}, buildErr
	}
	counts, _, err := o.store.DeadCounts(ctx)
	if err != nil {
		return deadReading{}, errors.Join(buildErr, err)
	}
	return deadReading{counts: counts, stopped: []StoppedStatus{{Topic: deadCountersSubject, Cause: "counters_unbuilt"}}}, nil
}

// healDeadCounts makes sure the counters are built and that every one decodes,
// repairing the ones that do not (they are derived data). It is what the relay
// does at the top of each loop and an operator's retry or discard does before
// it lowers a counter: a delete against a counter that is wrong would lower a
// number nobody had checked. The check reads the counters only (one row per
// pair), never the letters.
func (o *Outbox) healDeadCounts(ctx context.Context) error {
	if err := o.ensureDeadCounts(ctx); err != nil {
		return err
	}
	o.deadMu.Lock()
	defer o.deadMu.Unlock()
	totals, err := o.store.DeadTotals(ctx)
	if err != nil || len(totals.Unreadable) == 0 {
		return err
	}
	rep, err := o.store.RepairDeadCounts(ctx)
	if err != nil {
		return err
	}
	o.logDeadFixes(rep.Fixes, false)
	return nil
}

// logDeadFixes says what a repair changed. Counters created for letters that
// predate them are expected (seeding) and logged at Info; a counter that held a
// number other than the letters' is drift, never overwritten silently: Warn,
// with both numbers.
func (o *Outbox) logDeadFixes(fixes []outboxstore.DeadCountFix, seeding bool) {
	created := 0
	for _, f := range fixes {
		if seeding && f.Absent {
			created++
			continue
		}
		o.log.Warn("outbox: a dead-letter counter did not match its letters; it was rewritten from them",
			slog.String("consumer", f.Consumer), slog.String("topic", f.Topic), slog.String("shard", f.Shard),
			slog.Int("counter", f.Had), slog.Int("letters", f.Want),
			slog.Bool("counter_missing", f.Absent), slog.Bool("counter_unreadable", f.Unreadable))
	}
	if created > 0 {
		o.log.Info("outbox: dead-letter counters built from the stored letters", slog.Int("counters", created))
	}
}

// sameCounts reports whether two per-consumer counts agree, a consumer with no
// letters being the same as one that is missing.
func sameCounts(a, b map[string]int) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// deadLettered tells the health component that a message of the relay's was
// dead-lettered and its commit is done. The recount runs on settleCtx: the dead
// letter is durable even when the run was canceled, and Degraded should say so.
// A recount that fails is logged and left to the next refresh; there is no
// in-memory count to fall back on, because one that raced an operator's retry
// is how a retried letter used to leave the component Degraded.
func (r *relay) deadLettered(ctx context.Context) {
	// Counters not built (the loop's heal is retrying the build): a recount would
	// run the whole build scan again under the lock for every dead letter.
	if !r.o.deadSeeded.Load() {
		return
	}
	sctx, cancel := settleCtx(ctx)
	defer cancel()
	if _, err := r.o.syncDead(sctx, false); err != nil {
		r.fault("counting dead letters", err)
	}
}

// sortedTopics lists the durable topics of the catalog by name.
func (o *Outbox) sortedTopics() []string {
	var out []string
	for t := range o.cat.All() {
		if t.Durable != nil {
			out = append(out, t.Name)
		}
	}
	slices.Sort(out)
	return out
}

// topic resolves a durable topic of the catalog; the result is cached, the
// catalog being frozen once the App is built.
func (o *Outbox) topic(name string) (*topicInfo, error) {
	o.topicsMu.Lock()
	defer o.topicsMu.Unlock()
	if ti, ok := o.topicsMem[name]; ok {
		return ti, nil
	}
	spec, ok := o.cat.Lookup(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTopic, name)
	}
	if spec.Durable == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotDurable, name)
	}
	n := outboxstore.Partitions(spec.Durable.Partitions)
	if !outboxstore.ValidPartitions(n) {
		return nil, fmt.Errorf("%w: %s declares %d", ErrBadPartitions, name, spec.Durable.Partitions)
	}
	chk, err := newSchemaCheck(spec.Schema)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	ti := &topicInfo{name: name, partitions: n, spec: spec, check: chk}
	o.topicsMem[name] = ti
	return ti, nil
}

func (r *relay) summary() string {
	queued, total := r.sequenced.Load(), r.moved.Load()
	if total == 0 {
		return "no messages queued or processed"
	}
	return fmt.Sprintf("%d messages queued, %d delivery attempts processed", queued, total-queued)
}
