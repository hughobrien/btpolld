package poll

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/hughobrien/btpolld/internal/wave"
)

// seriesStart is when the invented device's history begins.
var seriesStart = time.Unix(1_700_000_000, 0)

// records are the invented history of a device that has completed hours
// [0, n): every sample's temperature is 20 C.
func records(n int) [][]byte {
	var out [][]byte
	for r := range n {
		b := make([]byte, wave.RecordLen)
		for i := range 12 {
			binary.LittleEndian.PutUint16(b[20+2*i:], 27315+2000)
		}
		binary.LittleEndian.PutUint32(b[218:], uint32(seriesStart.Unix()))
		binary.LittleEndian.PutUint16(b[228:], uint16(r))
		out = append(out, b)
	}
	return out
}

// sampleTimes are the times of the temperature samples added for den, in
// the order added.
func (s *sink) sampleTimes() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []time.Time
	for _, se := range s.series {
		if se.Labels["device"] == "den" && se.Labels["__name__"] == "airthings_temperature_celsius" {
			out = append(out, se.Samples[0].T)
		}
	}
	return out
}

// historyBetween counts the samples records(n) holds strictly between from and to.
func historyBetween(n int, from, to time.Time) int {
	c := 0
	for i := 1; i <= 12*n; i++ {
		t := seriesStart.Add(time.Duration(i) * 5 * time.Minute)
		if t.After(from) && t.Before(to) {
			c++
		}
	}
	return c
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func historyPoller(d Device) (*Poller, *fakeReader, *sink, *clock) {
	rd := &fakeReader{script: []func() ([]byte, error){ok(goodRaw)}, records: records(30)}
	s := &sink{}
	p := newPoller(rd, nil, s, Config{Waves: []Device{d}})
	c := &clock{seriesStart.Add(30*time.Hour + 20*time.Minute)}
	p.now = c.now
	return p, rd, s, c
}

func TestBackfillAtStart(t *testing.T) {
	p, rd, s, c := historyPoller(den[0])
	start := c.t
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != 1 || rd.asked[0] != 25 {
		t.Fatalf("asked %v", rd.asked)
	}
	// the read's own sample, plus the history of the last 24 hours
	want := 1 + historyBetween(30, start.Add(-24*time.Hour), start)
	if got := len(s.sampleTimes()); got != want {
		t.Fatalf("%d temperature samples, want %d", got, want)
	}
	c.advance(15 * time.Minute)
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != 1 {
		t.Fatalf("history asked for again on a regular poll: %v", rd.asked)
	}
}

func TestBackfillGapWaitsForTheDevice(t *testing.T) {
	p, rd, s, c := historyPoller(den[0])
	p.pollWave(context.Background(), den[0])
	last := c.t
	before := len(s.sampleTimes())

	// two hours of failed polls, but the device has not completed an hour since
	c.advance(2 * time.Hour)
	p.pollWave(context.Background(), den[0])
	if got := len(s.sampleTimes()) - before; got != 1 {
		t.Fatalf("%d samples, want only the read's", got)
	}
	if g := p.hist[den[0].MAC].gaps; len(g) != 1 {
		t.Fatalf("gaps %v", g)
	}

	// two more hours completed: the gap is filled up to them
	rd.records = records(32)
	c.advance(15 * time.Minute)
	before = len(s.sampleTimes())
	p.pollWave(context.Background(), den[0])
	gapEnd := last.Add(2 * time.Hour)
	// the start's gap ended in an hour not yet complete; it is filled now too
	if got, want := len(s.sampleTimes())-before, 1+historyBetween(32, seriesStart.Add(30*time.Hour), gapEnd); got != want {
		t.Fatalf("%d samples, want %d", got, want)
	}
	if g := p.hist[den[0].MAC].gaps; len(g) != 1 {
		t.Fatalf("gaps %v", g)
	}

	// not asked for again before the device can have completed another hour
	asked := len(rd.asked)
	c.advance(15 * time.Minute)
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != asked {
		t.Fatalf("asked before the device completed an hour: %v", rd.asked)
	}

	// one more: the rest of the gap, and nothing more is wanted
	rd.records = records(33)
	c.advance(15 * time.Minute)
	before = len(s.sampleTimes())
	p.pollWave(context.Background(), den[0])
	if got, want := len(s.sampleTimes())-before, 1+historyBetween(33, seriesStart.Add(32*time.Hour), gapEnd); got != want {
		t.Fatalf("%d samples, want %d", got, want)
	}
	if g := p.hist[den[0].MAC].gaps; len(g) != 0 {
		t.Fatalf("gaps left %v", g)
	}
	asked = len(rd.asked)
	c.advance(15 * time.Minute)
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != asked {
		t.Fatal("history asked for with nothing wanted")
	}
}

func TestHistoryMode(t *testing.T) {
	d := Device{Name: "den", MAC: "00:11:22:33:44:55", History: true}
	p, rd, s, c := historyPoller(d)
	start := c.t
	wait := p.pollWave(context.Background(), d)
	if got, want := len(s.sampleTimes()), historyBetween(30, start.Add(-24*time.Hour), start.Add(time.Hour)); got != want {
		t.Fatalf("%d samples, want %d (none from the current values)", got, want)
	}
	if v := s.values("den"); v["airthings_radon_short_term_bq_m3"] != 0 || v["airthings_co2_ppm"] != 0 {
		t.Fatalf("values %v", v)
	}
	// the device completes hour 30 at seriesStart+31h
	if want := seriesStart.Add(31*time.Hour + historySlack).Sub(start); wait != want {
		t.Fatalf("wait %v, want %v", wait, want)
	}
	rd.records = records(31)
	c.advance(wait)
	before := len(s.sampleTimes())
	p.pollWave(context.Background(), d)
	if got := len(s.sampleTimes()) - before; got != 12 {
		t.Fatalf("%d new samples, want 12", got)
	}
	if len(rd.asked) != 2 || rd.asked[1] != 2 {
		t.Fatalf("asked %v", rd.asked)
	}
}

func TestHistoryModeFailedPollRetries(t *testing.T) {
	d := Device{Name: "den", MAC: "00:11:22:33:44:55", History: true}
	p, rd, _, _ := historyPoller(d)
	rd.script = []func() ([]byte, error){fail}
	if wait := p.pollWave(context.Background(), d); wait != historyRetry {
		t.Fatalf("wait %v", wait)
	}
}

func TestHistoryAskedForLessThanBackfill(t *testing.T) {
	p, rd, s, c := historyPoller(den[0])
	rd.records = records(10) // ten hours held, a day wanted
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != 2 || rd.asked[0] != 25 || rd.asked[1] != 9 {
		t.Fatalf("asked %v", rd.asked)
	}
	if got, want := len(s.sampleTimes()), 1+historyBetween(10, c.t.Add(-24*time.Hour), c.t); got != want {
		t.Fatalf("%d samples", got)
	}
}

func TestHistoryStartsAtWhatIsStored(t *testing.T) {
	for _, history := range []bool{false, true} {
		d := Device{Name: "den", MAC: "00:11:22:33:44:55", History: history}
		p, rd, s, c := historyPoller(d)
		stored := c.t.Add(-3*time.Hour - 10*time.Minute)
		var sel string
		p.cfg.Stored = func(_ context.Context, selector string, _ time.Duration) (time.Time, bool, error) {
			sel = selector
			return stored, true, nil
		}
		p.pollWave(context.Background(), d)
		if sel != `airthings_temperature_celsius{job="btpolld",device="den"}` {
			t.Errorf("selector %s", sel)
		}
		if len(rd.asked) != 1 || rd.asked[0] != 4 {
			t.Errorf("history %v: asked %v", history, rd.asked)
		}
		want := historyBetween(30, stored, c.t.Add(time.Hour))
		if !history {
			want++ // the read's own sample
		}
		if got := len(s.sampleTimes()); got != want {
			t.Errorf("history %v: %d samples, want %d", history, got, want)
		}
	}
}

func TestHistoryStoredUnknown(t *testing.T) {
	p, rd, _, _ := historyPoller(den[0])
	p.cfg.Stored = func(context.Context, string, time.Duration) (time.Time, bool, error) {
		return time.Time{}, false, errors.New("unreachable")
	}
	p.pollWave(context.Background(), den[0])
	if len(rd.asked) != 1 || rd.asked[0] != 25 {
		t.Fatalf("asked %v, want the whole backfill", rd.asked)
	}
}
