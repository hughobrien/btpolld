package poll

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/hughobrien/btpolld/internal/bluez"
	"github.com/hughobrien/btpolld/internal/promwrite"
	"github.com/hughobrien/btpolld/internal/wave"
)

const goodRaw = "01514d7000000000880751c146032e0000001614" // radon 0/0
const noRadonRaw = "01514d70ffffffff880751c146032e0000001614"

type fakeReader struct {
	mu     sync.Mutex
	calls  []string
	script []func() ([]byte, error)
	cmds   []string // status queries
	cmdErr error

	records [][]byte    // what every history query sends
	asked   []int       // hours each history query asked for
	sub     chan []byte // the history subscription
}

func (f *fakeReader) Session(_ context.Context, mac string, fn func(bluez.Session) error) error {
	return fn(fakeSession{f, mac})
}

type fakeSession struct {
	f   *fakeReader
	mac string
}

func (s fakeSession) Read(_ context.Context, uuid string) ([]byte, error) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s.mac+" "+uuid)
	i := min(len(f.calls)-1, len(f.script)-1)
	b, err := f.script[i]()
	return b, err
}

func (s fakeSession) Subscribe(_ context.Context, uuid string) (<-chan []byte, func(), error) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if uuid != wave.History {
		return nil, nil, fmt.Errorf("subscribe to %s", uuid)
	}
	f.sub = make(chan []byte, 1024)
	return f.sub, func() {}, nil
}

// Command answers a history query with records, and every other command (a
// status query) with an invented 2.95 V reply, unless cmdErr is set.
func (s fakeSession) Command(_ context.Context, uuid string, cmd []byte) ([]byte, error) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmdErr != nil {
		if cmd[0] == wave.StatusQuery {
			f.cmds = append(f.cmds, fmt.Sprintf("%s %s %x", s.mac, uuid, cmd))
		}
		return nil, f.cmdErr
	}
	if cmd[0] == 0x71 { // series query
		b := []byte{0x71, 0, 0x54, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint16(b[11:], uint16(len(f.records)))
		return b, nil
	}
	if cmd[0] == 0x01 {
		hours := int(binary.LittleEndian.Uint16(cmd[5:]))
		f.asked = append(f.asked, hours)
		if hours+1 > len(f.records) { // more than it holds
			return []byte{1, 2}, nil
		}
		for _, r := range f.records {
			f.sub <- r
		}
		b := []byte{1, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(b[2:], uint32(len(f.records)))
		return b, nil
	}
	f.cmds = append(f.cmds, fmt.Sprintf("%s %s %x", s.mac, uuid, cmd))
	b := make([]byte, 30)
	b[0], b[26], b[27] = cmd[0], 0x86, 0x0b
	return b, nil
}

func ok(h string) func() ([]byte, error) {
	return func() ([]byte, error) { b, _ := hex.DecodeString(h); return b, nil }
}

func fail() ([]byte, error) { return nil, errors.New("not available") }

// sink records what is added and counts flushes.
type sink struct {
	mu        sync.Mutex
	series    []promwrite.Series
	flushes   int
	flushErrs []error
}

func (s *sink) Add(series ...promwrite.Series) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.series = append(s.series, series...)
}

func (s *sink) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushes++
	s.flushErrs = append(s.flushErrs, ctx.Err())
	return nil
}

// values returns name -> value of the series added for a device.
func (s *sink) values(device string) map[string]float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]float64{}
	for _, se := range s.series {
		if se.Labels["device"] == device {
			out[se.Labels["__name__"]] = se.Samples[0].V
		}
	}
	return out
}

func newPoller(rd Reader, ln Listener, s *sink, cfg Config) *Poller {
	cfg.Job = "btpolld"
	p := New(cfg, rd, ln, s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.sleep = func(context.Context, time.Duration) {}
	return p
}

var den = []Device{{Name: "den", MAC: "00:11:22:33:44:55"}}

func TestPollWaveAddsReading(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){ok(goodRaw)}}
	s := &sink{}
	p := newPoller(rd, nil, s, Config{Waves: den})
	p.PollWaves(context.Background())
	v := s.values("den")
	for name, want := range map[string]float64{
		"airthings_co2_ppm": 838, "airthings_temperature_celsius": 19.28, "airthings_humidity_percent": 40.5,
		"airthings_pressure_hpa": 989.78, "airthings_radon_short_term_bq_m3": 0,
	} {
		if v[name] != want {
			t.Errorf("%s = %v, want %v", name, v[name], want)
		}
	}
	if s.flushes != 1 {
		t.Errorf("flushes = %d", s.flushes)
	}
	if got := rd.calls[0]; got != "00:11:22:33:44:55 b42e2a68-ade7-11e4-89d3-123b93f75cba" {
		t.Errorf("read %q", got)
	}
	if s.series[0].Labels["job"] != "btpolld" {
		t.Errorf("labels %v", s.series[0].Labels)
	}
}

func TestRadonOmittedWhenUnavailable(t *testing.T) {
	s := &sink{}
	newPoller(&fakeReader{script: []func() ([]byte, error){ok(noRadonRaw)}}, nil, s, Config{Waves: den}).PollWaves(context.Background())
	v := s.values("den")
	if _, has := v["airthings_radon_short_term_bq_m3"]; has || v["airthings_co2_ppm"] != 838 {
		t.Fatalf("%v", v)
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){fail, fail, ok(goodRaw)}}
	s := &sink{}
	newPoller(rd, nil, s, Config{Waves: den}).PollWaves(context.Background())
	if len(rd.calls) != 3 || s.values("den")["airthings_co2_ppm"] != 838 {
		t.Fatalf("calls %d", len(rd.calls))
	}
}

func TestFailureAddsNothing(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){fail}}
	s := &sink{}
	newPoller(rd, nil, s, Config{Waves: den}).PollWaves(context.Background())
	if len(rd.calls) != 3 || len(s.series) != 0 {
		t.Fatalf("calls %d, series %d", len(rd.calls), len(s.series))
	}
}

func TestBadPayloadAddsNothing(t *testing.T) {
	s := &sink{}
	newPoller(&fakeReader{script: []func() ([]byte, error){ok("0102")}}, nil, s, Config{Waves: den}).PollWaves(context.Background())
	if len(s.series) != 0 {
		t.Fatal("a bad payload was pushed")
	}
}

type fakeListener struct {
	mu      sync.Mutex
	adverts []bluez.Advert
	fail    error // returned once, before any advert
	calls   int
}

func (f *fakeListener) Listen(ctx context.Context, mac string, company uint16, serviceUUID string, fn func(bluez.Advert)) error {
	f.mu.Lock()
	f.calls++
	fail := f.fail
	f.fail = nil
	f.mu.Unlock()
	if fail != nil {
		return fail
	}
	for _, a := range f.adverts {
		fn(a)
	}
	<-ctx.Done()
	return ctx.Err()
}

func mkAdvert(t *testing.T, h string, rssi int16) bluez.Advert {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	return bluez.Advert{Data: b, RSSI: rssi}
}

var probe = []Device{{Name: "probe", MAC: "00:11:22:33:44:66"}}

func TestThermometerSample(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	a := mkAdvert(t, "aabbccddeeff1b0203962600", -90) // 22.3 C, 38 % (0x26)
	a.Service = []byte{0x77, 0, 0xd5}
	p.hear(probe[0], a)
	v := s.values("probe")
	for name, want := range map[string]float64{
		"switchbot_temperature_celsius": 22.3, "switchbot_humidity_percent": 38, "switchbot_rssi_dbm": -90, "switchbot_battery_percent": 85,
	} {
		if v[name] != want {
			t.Errorf("%s = %v, want %v", name, v[name], want)
		}
	}
	for _, name := range []string{"switchbot_dew_point_celsius", "switchbot_absolute_humidity_g_m3", "switchbot_vapor_pressure_deficit_kpa"} {
		if _, has := v[name]; !has {
			t.Errorf("missing %s", name)
		}
	}
}

func TestThermometerBatteryAbsentWithoutServiceData(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	p.hear(probe[0], mkAdvert(t, "aabbccddeeff1b0203962600", -90))
	if _, has := s.values("probe")["switchbot_battery_percent"]; has {
		t.Error("battery pushed without service data")
	}
}

func TestBadAdvertIgnored(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	p.hear(probe[0], bluez.Advert{Data: []byte{1, 2}})
	if len(s.series) != 0 {
		t.Fatal("a bad advertisement was pushed")
	}
}

func TestRunListensRestartsAndSamples(t *testing.T) {
	ln := &fakeListener{fail: errors.New("no adapter"), adverts: []bluez.Advert{mkAdvert(t, "aabbccddeeff1b0203962600", -80)}}
	s := &sink{}
	p := newPoller(nil, ln, s, Config{Thermometers: probe, ThermoInterval: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for s.values("probe")["switchbot_temperature_celsius"] != 22.3 {
		if time.Now().After(deadline) {
			t.Fatal("no sample after the listener failed once")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if ln.calls != 2 {
		t.Fatalf("listen calls %d", ln.calls)
	}
}

func count(s *sink, device, name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.series {
		if x.Labels["device"] == device && x.Labels["__name__"] == name {
			n += len(x.Samples)
		}
	}
	return n
}

func TestPrefixRenamesSeries(t *testing.T) {
	s := &sink{}
	d := []Device{{Name: "den", MAC: "00:11:22:33:44:55", Prefix: "wave", Labels: map[string]string{"room": "den"}}}
	newPoller(&fakeReader{script: []func() ([]byte, error){ok(goodRaw)}}, nil, s, Config{Waves: d}).PollWaves(context.Background())
	v := s.values("den")
	if v["wave_co2_ppm"] != 838 {
		t.Errorf("renamed series missing: %v", v)
	}
	if _, has := v["airthings_co2_ppm"]; has {
		t.Error("old name still pushed")
	}
	if got := s.series[0].Labels["room"]; got != "den" || s.series[0].Labels["device"] != "den" || s.series[0].Labels["job"] != "btpolld" {
		t.Errorf("labels %v", s.series[0].Labels)
	}

	s = &sink{}
	pr := []Device{{Name: "probe", MAC: "00:11:22:33:44:66", Prefix: "fridge"}}
	p := newPoller(nil, nil, s, Config{Thermometers: pr})
	p.hear(pr[0], mkAdvert(t, "aabbccddeeff1b0203962600", -90))
	if s.values("probe")["fridge_temperature_celsius"] != 22.3 {
		t.Errorf("renamed thermometer series missing: %v", s.values("probe"))
	}
}

// quietListener hears nothing until ctx ends, like a scan that has died.
type quietListener struct{}

func (quietListener) Listen(ctx context.Context, _ string, _ uint16, _ string, _ func(bluez.Advert)) error {
	<-ctx.Done()
	return ctx.Err()
}

// tickingListener hears the same advertisement every few milliseconds.
type tickingListener struct{ a bluez.Advert }

func (l tickingListener) Listen(ctx context.Context, _ string, _ uint16, _ string, fn func(bluez.Advert)) error {
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			fn(l.a)
		}
	}
}

func runFor(t *testing.T, p *Poller, d time.Duration) (error, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	select {
	case err := <-done:
		return err, ctx.Err() == nil // ended before the deadline
	case <-time.After(d + 2*time.Second):
		t.Fatal("Run did not return")
		return nil, false
	}
}

func TestRunEndsWhenNothingHeard(t *testing.T) {
	p := newPoller(nil, quietListener{}, &sink{}, Config{Thermometers: probe, DeadAfter: 30 * time.Millisecond})
	err, early := runFor(t, p, 2*time.Second)
	if !errors.Is(err, ErrScanDead) || !early {
		t.Fatalf("err %v, ended early %v; want ErrScanDead well before the deadline", err, early)
	}
}

// steppingClock is a goroutine-safe fake clock that only moves when told to.
type steppingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *steppingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *steppingClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// steppingListener hears the same advertisement every few milliseconds of
// wall time and moves the fake clock one millisecond per advertisement. The
// watchdog reads that clock, so the time it sees quiet is bounded by one step
// however long the scheduler stalls the test.
type steppingListener struct {
	tickingListener
	c *steppingClock
}

func (l steppingListener) Listen(ctx context.Context, a string, b uint16, c string, fn func(bluez.Advert)) error {
	return l.tickingListener.Listen(ctx, a, b, c, func(ad bluez.Advert) {
		l.c.advance(time.Millisecond)
		fn(ad)
	})
}

func TestRunKeepsGoingWhileHeard(t *testing.T) {
	c := &steppingClock{t: time.Unix(1000, 0)}
	ln := steppingListener{tickingListener{mkAdvert(t, "aabbccddeeff1b0203962600", -80)}, c}
	p := newPoller(nil, ln, &sink{}, Config{Thermometers: probe, DeadAfter: 30 * time.Millisecond})
	p.now = c.now
	if err, early := runFor(t, p, 200*time.Millisecond); err != nil || early {
		t.Fatalf("err %v, ended early %v; want a clean end at the deadline", err, early)
	}
}

func TestNoWatchdogWithoutBroadcastDevices(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){ok(goodRaw)}}
	p := newPoller(rd, quietListener{}, &sink{}, Config{Waves: den, DeadAfter: 30 * time.Millisecond})
	if err, early := runFor(t, p, 200*time.Millisecond); err != nil || early {
		t.Fatalf("err %v, ended early %v; a Wave Plus alone must not arm the watchdog", err, early)
	}
}

func unresponsive() ([]byte, error) {
	return nil, fmt.Errorf("list bluez objects: %w: %w", bluez.ErrUnresponsive, context.DeadlineExceeded)
}

func TestRunEndsWhenBluezStuck(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){unresponsive}}
	s := &sink{}
	p := newPoller(rd, quietListener{}, s, Config{Waves: den})
	err, early := runFor(t, p, 2*time.Second)
	if !errors.Is(err, ErrBluezStuck) || !early {
		t.Fatalf("err %v, ended early %v; want ErrBluezStuck well before the deadline", err, early)
	}
	if n := len(rd.calls); n != stuckAfter {
		t.Errorf("%d reads, want %d", n, stuckAfter)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.flushErrs) == 0 {
		t.Error("expected at least one flush on exit")
	}
	for i, ferr := range s.flushErrs {
		if ferr != nil {
			t.Errorf("flush %d called with cancelled context: %v", i, ferr)
		}
	}
}

func TestOtherFailuresAreNotStuck(t *testing.T) {
	// A device that is away fails differently; it must not restart bluetoothd,
	// nor make one unanswered read count towards another.
	for name, script := range map[string][]func() ([]byte, error){
		"away":        {fail},
		"interleaved": {unresponsive, fail, unresponsive, fail},
	} {
		rd := &fakeReader{script: script}
		p := newPoller(rd, quietListener{}, &sink{}, Config{Waves: den})
		if err, early := runFor(t, p, 200*time.Millisecond); err != nil || early {
			t.Errorf("%s: err %v, ended early %v; want a clean end at the deadline", name, err, early)
		}
	}
}

// Every advertisement is forwarded, steady or not, at the time it was heard;
// the server decides what to do with the repeats.
func TestEveryAdvertisementIsForwarded(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	const temp = "switchbot_temperature_celsius"
	same := mkAdvert(t, "aabbccddeeff1b0203962600", -90)
	for i := range 5 {
		now = now.Add(2 * time.Second)
		a := same
		a.RSSI -= int16(i)
		p.hear(probe[0], a)
	}
	if n := count(s, "probe", temp); n != 5 {
		t.Fatalf("%d temperature samples for 5 advertisements", n)
	}
	last := s.series[len(s.series)-1]
	if !last.Samples[0].T.Equal(now) {
		t.Errorf("sample time %v, want %v", last.Samples[0].T, now)
	}
}

// The battery arrives in the advert's service data when BlueZ has it (it
// keeps the last it heard); an advert without it forwards no battery.
func TestBatteryOnlyWhenAdvertCarriesIt(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	a := mkAdvert(t, "aabbccddeeff1b0203962600", -90)
	a.Service = []byte{0x77, 0, 0xd5}
	p.hear(probe[0], a)
	if got := s.values("probe")["switchbot_battery_percent"]; got != 85 {
		t.Errorf("battery %v, want 85", got)
	}
	n := count(s, "probe", "switchbot_battery_percent")
	p.hear(probe[0], mkAdvert(t, "aabbccddeeff1b0203972600", -90))
	if count(s, "probe", "switchbot_battery_percent") != n {
		t.Error("a battery sample was invented")
	}
}

func TestSignalForwardedAsIs(t *testing.T) {
	s := &sink{}
	p := newPoller(nil, nil, s, Config{Thermometers: probe})
	p.hear(probe[0], mkAdvert(t, "aabbccddeeff1b0203962600", 0))
	if v, has := s.values("probe")["switchbot_rssi_dbm"]; !has || v != 0 {
		t.Error("the signal was not forwarded as it came")
	}
}

// A Wave Plus advertisement forwards its signal strength alone.
func TestWaveAdvertisementForwardsSignal(t *testing.T) {
	d := Device{Name: "w", MAC: "00:11:22:33:44:77"}
	ln := &fakeListener{adverts: []bluez.Advert{{Data: []byte{1}, RSSI: -66}}}
	s := &sink{}
	p := newPoller(&fakeReader{script: []func() ([]byte, error){fail}}, ln, s, Config{Waves: []Device{d}, WaveInterval: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for s.values("w")["airthings_rssi_dbm"] != -66 {
		if time.Now().After(deadline) {
			t.Fatal("no signal sample from a Wave Plus advertisement")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestThermometersShareFlushLoop(t *testing.T) {
	two := []Device{
		{Name: "p1", MAC: "00:11:22:33:44:66"},
		{Name: "p2", MAC: "00:11:22:33:44:67"},
	}
	ln := tickingListener{mkAdvert(t, "aabbccddeeff1b0203962600", -80)}
	s := &sink{}
	p := newPoller(nil, ln, s, Config{Thermometers: two, ThermoInterval: 20 * time.Millisecond})
	runFor(t, p, 90*time.Millisecond)
	s.mu.Lock()
	flushes := s.flushes
	s.mu.Unlock()
	// 90ms / 20ms = 4 ticks + 1 final flush on exit = ~5; per-device tickers would be ~9.
	if flushes < 3 || flushes > 6 {
		t.Errorf("flushes = %d, want 3..6 for a single shared flush loop", flushes)
	}
}

func TestStatusOncePerInterval(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){ok(goodRaw)}}
	s := &sink{}
	p := newPoller(rd, nil, s, Config{Waves: den})
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	p.PollWaves(context.Background())
	if len(rd.cmds) != 1 || rd.cmds[0] != "00:11:22:33:44:55 b42e2d06-ade7-11e4-89d3-123b93f75cba 6d" {
		t.Fatalf("commands %q", rd.cmds)
	}
	if v := s.values("den")["airthings_battery_volts"]; v != 2.95 {
		t.Fatalf("battery %v", v)
	}
	now = now.Add(23 * time.Hour)
	p.PollWaves(context.Background())
	if len(rd.cmds) != 1 {
		t.Fatalf("asked again after 23 h: %q", rd.cmds)
	}
	now = now.Add(time.Hour)
	p.PollWaves(context.Background())
	if len(rd.cmds) != 2 {
		t.Fatalf("not asked after 24 h: %q", rd.cmds)
	}
}

func TestStatusFailureRetriedNextPoll(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){ok(goodRaw)}, cmdErr: errors.New("no reply")}
	s := &sink{}
	p := newPoller(rd, nil, s, Config{Waves: den})
	p.PollWaves(context.Background())
	if _, has := s.values("den")["airthings_battery_volts"]; has || s.values("den")["airthings_co2_ppm"] != 838 {
		t.Fatalf("values %v", s.values("den"))
	}
	rd.cmdErr = nil
	p.PollWaves(context.Background())
	if len(rd.cmds) != 2 || s.values("den")["airthings_battery_volts"] != 2.95 {
		t.Fatalf("commands %q, values %v", rd.cmds, s.values("den"))
	}
}

func TestNoStatusWhenReadFails(t *testing.T) {
	rd := &fakeReader{script: []func() ([]byte, error){fail}}
	newPoller(rd, nil, &sink{}, Config{Waves: den}).PollWaves(context.Background())
	if len(rd.cmds) != 0 {
		t.Fatalf("commands %q", rd.cmds)
	}
}
