package poll

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/hughobrien/btpolld/internal/bluez"
	"github.com/hughobrien/btpolld/internal/metric"
	"github.com/hughobrien/btpolld/internal/wave"
)

// A Wave Plus keeps days of five-minute samples, sent as one record per
// completed hour (docs/wave-plus.md). btpolld uses them two ways:
//
//   - a device read for its current values (the default) has gaps filled
//     from it: at start, the last Config.Backfill; after missed polls, the
//     time between the last good read and this one. A gap that ends in an
//     hour the device has not completed stays wanted, and is asked for again
//     at later polls, until the history reaches its end.
//   - a device read for its history (Device.History) is read once an hour,
//     just after the device completes the hour, for everything newer than
//     what was pushed; its current values give only radon.
//
// Where the history starts is the receiver's to say: at a device's first poll,
// the newest sample it holds (Config.Stored), or the last Config.Backfill if
// that is later or the receiver cannot say. So a restart does not push again
// what the receiver has. What is kept is only what is still wanted from the
// history, never a value.

const (
	historyPerHour = time.Second     // added to the read timeout per hour of history asked for
	historyIdle    = 5 * time.Second // a history that sends nothing for this long has ended
	historySlack   = 2 * time.Minute // after the device completes an hour, before asking for it
	gapFactor      = 3               // a read more than gapFactor/2 intervals after the last good one opens a gap
)

// maxHistoryHours is the most history asked for at once: the backfill window
// (older samples would not be pushed: see MaxSampleAge).
func (p *Poller) maxHistoryHours() int {
	return int(p.cfg.Backfill.Hours()) + 1
}

// histState is what is still wanted from a Wave Plus's history.
type histState struct {
	lastGood time.Time // current mode: the last good read
	gaps     []gap     // current mode: spans to fill, oldest first
	cursor   time.Time // history mode: the newest sample pushed
	newest   time.Time // the newest sample the device has sent
	since    time.Time // where the history starts: set by seed at the first poll
}

// seed sets where d's history starts, at its first poll. Call it with readMu
// held.
func (p *Poller) seed(ctx context.Context, d Device) {
	st := p.histState(d)
	if !st.since.IsZero() {
		return
	}
	since := p.now().Add(-p.cfg.Backfill)
	if p.cfg.Stored != nil {
		name := metric.Rename([]metric.Metric{{Name: wave.Prefix + "_temperature_celsius"}}, wave.Prefix, d.Prefix)[0].Name
		sel := fmt.Sprintf("%s{job=%q,device=%q}", name, p.cfg.Job, d.Name)
		qctx, cancel := context.WithTimeout(ctx, p.cfg.FlushTimeout)
		t, ok, err := p.cfg.Stored(qctx, sel, p.cfg.Backfill)
		cancel()
		switch {
		case err != nil:
			p.log.Warn("stored history unknown", "device", d.Name, "err", err)
		case ok && t.After(since):
			since = t
		}
	}
	st.since = since
}

// ready reports whether the device may have history from after t that it has
// not sent yet: it completes an hour an hour after its newest sample.
func (st *histState) ready(t, now time.Time) bool {
	return st.newest.IsZero() || t.Before(st.newest) || !now.Before(st.newest.Add(time.Hour+historySlack))
}

type gap struct{ from, to time.Time } // exclusive at both ends

func (p *Poller) histState(d Device) *histState {
	st, ok := p.hist[d.MAC]
	if !ok {
		st = &histState{}
		p.hist[d.MAC] = st
	}
	return st
}

// opens reports the gap a good read of d at now would close, if any.
func (p *Poller) opens(d Device, st *histState, now time.Time) (gap, bool) {
	if st.lastGood.IsZero() {
		return gap{st.since, now}, true
	}
	if now.Sub(st.lastGood)*2 > p.every(d, p.cfg.WaveInterval)*gapFactor {
		return gap{st.lastGood, now}, true
	}
	return gap{}, false
}

// historyHours is how many hours of history a poll of d at now should ask
// for: zero for none. Call it with readMu held.
func (p *Poller) historyHours(d Device, now time.Time) int {
	st := p.histState(d)
	var from time.Time
	if d.History {
		from = st.cursor
		if from.IsZero() {
			from = st.since
		}
	} else {
		gaps := st.gaps
		if g, ok := p.opens(d, st, now); ok {
			gaps = append(gaps[:len(gaps):len(gaps)], g)
		}
		wanted := false
		for _, g := range gaps {
			wanted = wanted || st.ready(g.from, now)
			if from.IsZero() || g.from.Before(from) {
				from = g.from
			}
		}
		if !wanted {
			return 0
		}
	}
	h := int(now.Sub(from).Hours()) + 1 // the device adds the hour in progress
	return min(max(h, 1), p.maxHistoryHours())
}

// fetchHistory asks the device for its last hours of history and collects the
// records it sends. A history cut short returns what came, with an error.
func fetchHistory(ctx context.Context, s bluez.Session, hours int) ([]wave.Sample, error) {
	vals, stop, err := s.Subscribe(ctx, wave.History)
	if err != nil {
		return nil, err
	}
	defer stop()
	reply, err := s.Command(ctx, wave.Command, wave.HistoryQuery(hours))
	if err != nil {
		return nil, err
	}
	n, err := wave.ParseHistoryReply(reply)
	if errors.Is(err, wave.ErrHistoryRefused) {
		// asked for more than it holds: ask how much that is, and for that
		reply, err = s.Command(ctx, wave.Command, wave.SeriesQuery)
		if err != nil {
			return nil, err
		}
		_, held, err := wave.ParseSeriesReply(reply)
		if err != nil {
			return nil, err
		}
		if held < 2 {
			return nil, nil // nothing complete yet
		}
		if reply, err = s.Command(ctx, wave.Command, wave.HistoryQuery(min(hours, held-1))); err != nil {
			return nil, err
		}
		n, err = wave.ParseHistoryReply(reply)
	}
	if err != nil {
		return nil, err
	}
	var out []wave.Sample
	idle := time.NewTimer(historyIdle)
	defer idle.Stop()
	for got := 0; got < n; {
		select {
		case <-ctx.Done():
			return out, fmt.Errorf("history: %d of %d records: %w", got, n, ctx.Err())
		case <-idle.C:
			return out, fmt.Errorf("history: %d of %d records, then nothing", got, n)
		case v, ok := <-vals:
			if !ok {
				return out, fmt.Errorf("history: %d of %d records: %w", got, n, errors.New("subscription closed"))
			}
			got++
			rec, err := wave.ParseRecord(v)
			if err != nil {
				return out, fmt.Errorf("history: record %d of %d: %w", got, n, err)
			}
			out = append(out, rec...)
			idle.Reset(historyIdle)
		}
	}
	return out, nil
}

// takeHistory pushes what a good poll of d at now got from the history,
// notes what is still wanted, and returns how long to wait before the next
// poll (zero for the interval). Call it with readMu held.
func (p *Poller) takeHistory(d Device, res waveResult, now time.Time) time.Duration {
	st := p.histState(d)
	if res.histErr != nil {
		p.log.Warn("history cut short", "device", d.Name, "err", res.histErr)
	}
	samples := res.samples
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].Time.Before(samples[j].Time) })
	var newest time.Time
	if len(samples) > 0 {
		newest = samples[len(samples)-1].Time
	}
	if newest.After(st.newest) {
		st.newest = newest
	}
	pushed := 0
	push := func(s wave.Sample) {
		p.add(d, wave.Prefix, s.Time, s.Metrics())
		pushed++
	}

	if d.History {
		from := st.cursor
		if from.IsZero() {
			from = st.since
		}
		for _, s := range samples {
			if s.Time.After(from) {
				push(s)
			}
		}
		if newest.After(st.cursor) {
			st.cursor = newest
		}
		if res.asked {
			p.log.Info("history", "device", d.Name, "samples", pushed, "newest", newest.Format(time.RFC3339))
		}
		if st.cursor.IsZero() {
			return historyRetry
		}
		wait := st.cursor.Add(time.Hour + historySlack).Sub(now)
		return min(max(wait, time.Minute), 2*time.Hour)
	}

	if g, ok := p.opens(d, st, now); ok {
		if n := len(st.gaps); n > 0 && !g.from.After(st.gaps[n-1].to) {
			st.gaps[n-1].to = g.to // touches the last: one gap
		} else {
			st.gaps = append(st.gaps, g)
		}
	}
	st.lastGood = now
	if !res.asked {
		return 0
	}
	var left []gap
	for _, g := range st.gaps {
		for _, s := range samples {
			if s.Time.After(g.from) && s.Time.Before(g.to) {
				push(s)
			}
		}
		switch {
		case !newest.Before(g.to): // filled as far as it goes
		case g.to.Before(now.Add(-time.Duration(p.maxHistoryHours()) * time.Hour)): // too old to ask for
		default:
			if newest.After(g.from) {
				g.from = newest
			}
			left = append(left, g)
		}
	}
	st.gaps = left
	p.log.Info("backfill", "device", d.Name, "samples", pushed, "gaps_left", len(left))
	return 0
}
