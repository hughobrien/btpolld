package wave

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/hughobrien/btpolld/internal/metric"
)

// History is the characteristic the device sends its history records on, as
// notifications, after a HistoryQuery on Command.
const History = "b42e2fc2-ade7-11e4-89d3-123b93f75cba"

// historyCommand starts a HistoryQuery and its reply.
const historyCommand = 0x01

// RecordLen is the length of one history record: one hour, twelve samples.
const RecordLen = 230

// HistoryQuery is the command that asks for the last hours of history (whole
// hours only; the device sends one more than asked for).
func HistoryQuery(hours int) []byte {
	b := []byte{historyCommand, 2, 0, 0, 0, 0, 0, 0, 0}
	binary.LittleEndian.PutUint16(b[5:], uint16(min(max(hours, 1), 0xFFFF)))
	return b
}

// ErrHistoryRefused is the device's answer to a HistoryQuery for more hours
// than it holds (status 2).
var ErrHistoryRefused = errors.New("wave plus history query refused")

// ParseHistoryReply decodes the reply to a HistoryQuery: how many records
// will follow.
func ParseHistoryReply(b []byte) (int, error) {
	if len(b) >= 2 && b[0] == historyCommand && b[1] != 0 {
		return 0, fmt.Errorf("%w: status %d", ErrHistoryRefused, b[1])
	}
	if len(b) < 6 {
		return 0, fmt.Errorf("wave plus history reply: %d bytes, want 6", len(b))
	}
	if b[0] != historyCommand {
		return 0, fmt.Errorf("wave plus history reply: starts %x", b[:2])
	}
	return int(binary.LittleEndian.Uint32(b[2:])), nil
}

// SeriesQuery asks for the history series: when it began and how many hourly
// records it holds.
var SeriesQuery = []byte{0x71, 0x54, 0x00}

// ParseSeriesReply decodes the reply to SeriesQuery: 71, status, 54, uint32
// series start, two uint16s, uint16 record count, uint16.
func ParseSeriesReply(b []byte) (start time.Time, records int, err error) {
	if len(b) < 15 {
		return time.Time{}, 0, fmt.Errorf("wave plus series reply: %d bytes, want 15", len(b))
	}
	if b[0] != SeriesQuery[0] || b[1] != 0 || b[2] != SeriesQuery[1] {
		return time.Time{}, 0, fmt.Errorf("wave plus series reply: starts %x", b[:3])
	}
	return time.Unix(int64(binary.LittleEndian.Uint32(b[3:])), 0), int(binary.LittleEndian.Uint16(b[11:])), nil
}

// Sample is one five-minute history sample. A field the device left empty
// (all bits set) is nil.
type Sample struct {
	Time        time.Time // the end of the five minutes it covers
	Temperature *float64  // degrees Celsius
	Humidity    *float64  // % relative humidity
	Pressure    *float64  // hPa
	CO2         *uint16   // ppm
	VOC         *uint16   // ppb
	Light       *uint8    // unitless, as in the current values
}

// ParseRecord decodes one history record into its twelve samples, oldest
// first. The layout is in docs/wave-plus.md: little-endian; temperature in
// hundredths of a kelvin at 20, humidity in half percent at 44, pressure in
// fiftieths of a hPa at 56, CO2 at 80, (x, VOC, y) at 104, light at 200, the
// series start (Unix time) at 218 and the record number at 228. Sample i
// covers the five minutes ending at start + record*3600 + (i+1)*300 s, by the
// device's clock.
func ParseRecord(b []byte) ([]Sample, error) {
	if len(b) < RecordLen {
		return nil, fmt.Errorf("wave plus history record: %d bytes, want %d", len(b), RecordLen)
	}
	u16 := func(off int) uint16 { return binary.LittleEndian.Uint16(b[off:]) }
	start := int64(binary.LittleEndian.Uint32(b[218:]))
	rec := int64(u16(228))
	out := make([]Sample, 12)
	for i := range out {
		s := Sample{Time: time.Unix(start+rec*3600+int64(i+1)*300, 0)}
		if v := u16(20 + 2*i); v != 0xFFFF {
			s.Temperature = ptr(float64(int(v)-27315) / 100)
		}
		if v := b[44+i]; v != 0xFF {
			s.Humidity = ptr(float64(v) / 2)
		}
		if v := u16(56 + 2*i); v != 0xFFFF {
			s.Pressure = ptr(float64(v) / 50)
		}
		if v := u16(80 + 2*i); v != 0xFFFF {
			s.CO2 = ptr(v)
		}
		if v := u16(104 + 8*i + 2); v != 0xFFFF {
			s.VOC = ptr(v)
		}
		if v := b[200+i]; v != 0xFF {
			s.Light = ptr(v)
		}
		out[i] = s
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }

// Metrics are the series a history sample becomes: the same names as the
// current values (radon aside, which the history holds only per hour and
// averaged differently).
func (s Sample) Metrics() []metric.Metric {
	var m []metric.Metric
	add := func(name string, ok bool, v float64) {
		if ok {
			m = append(m, metric.Metric{Name: name, Value: v})
		}
	}
	add("airthings_co2_ppm", s.CO2 != nil, float64(deref(s.CO2)))
	add("airthings_voc_ppb", s.VOC != nil, float64(deref(s.VOC)))
	add("airthings_temperature_celsius", s.Temperature != nil, deref(s.Temperature))
	add("airthings_humidity_percent", s.Humidity != nil, deref(s.Humidity))
	add("airthings_pressure_hpa", s.Pressure != nil, deref(s.Pressure))
	add("airthings_light", s.Light != nil, float64(deref(s.Light)))
	return m
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// RadonMetrics are the radon series of a current-values reading, for history
// mode, which takes everything else from the history.
func (r Reading) RadonMetrics() []metric.Metric {
	var m []metric.Metric
	for _, x := range r.Metrics() {
		if x.Name == "airthings_radon_short_term_bq_m3" || x.Name == "airthings_radon_long_term_bq_m3" {
			m = append(m, x)
		}
	}
	return m
}
