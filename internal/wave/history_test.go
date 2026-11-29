package wave

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

// record builds an invented history record: series start, record number, and
// sample i at 20 + i/10 degrees.
func record(start int64, recno uint16) []byte {
	b := make([]byte, RecordLen)
	for i := range 12 {
		binary.LittleEndian.PutUint16(b[20+2*i:], uint16(27315+2000+10*i)) // 20.00 + 0.1i C
		b[44+i] = 90                                                       // 45 %
		binary.LittleEndian.PutUint16(b[56+2*i:], 50000)                   // 1000 hPa
		binary.LittleEndian.PutUint16(b[80+2*i:], uint16(500+i))           // CO2
		binary.LittleEndian.PutUint16(b[104+8*i+2:], uint16(100+i))        // VOC
		b[200+i] = uint8(10 + i)                                           // light
	}
	binary.LittleEndian.PutUint32(b[218:], uint32(start))
	binary.LittleEndian.PutUint16(b[228:], recno)
	return b
}

func TestParseRecord(t *testing.T) {
	ss, err := ParseRecord(record(1_000_000, 3))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 12 {
		t.Fatalf("%d samples", len(ss))
	}
	first, last := ss[0], ss[11]
	if want := time.Unix(1_000_000+3*3600+300, 0); !first.Time.Equal(want) {
		t.Errorf("first at %v, want %v", first.Time, want)
	}
	if want := time.Unix(1_000_000+4*3600, 0); !last.Time.Equal(want) {
		t.Errorf("last at %v, want %v", last.Time, want)
	}
	if *first.Temperature != 20 || *last.Temperature != 21.1 || *first.Humidity != 45 || *first.Pressure != 1000 ||
		*last.CO2 != 511 || *last.VOC != 111 || *last.Light != 21 {
		t.Errorf("first %+v, last %+v", first, last)
	}
	if m := first.Metrics(); len(m) != 6 {
		t.Errorf("metrics %v", m)
	}
}

func TestParseRecordEmptyFields(t *testing.T) {
	b := record(1_000_000, 0)
	binary.LittleEndian.PutUint16(b[20:], 0xFFFF)
	b[44] = 0xFF
	ss, err := ParseRecord(b)
	if err != nil {
		t.Fatal(err)
	}
	if ss[0].Temperature != nil || ss[0].Humidity != nil || len(ss[0].Metrics()) != 4 {
		t.Fatalf("%+v", ss[0])
	}
	if _, err := ParseRecord(b[:229]); err == nil {
		t.Fatal("short record accepted")
	}
}

func TestHistoryQueryAndReply(t *testing.T) {
	q := HistoryQuery(24)
	if len(q) != 9 || q[0] != 1 || q[1] != 2 || binary.LittleEndian.Uint16(q[5:]) != 24 {
		t.Fatalf("query %x", q)
	}
	if n, err := ParseHistoryReply([]byte{1, 0, 25, 0, 0, 0}); err != nil || n != 25 {
		t.Fatalf("reply %d %v", n, err)
	}
	for _, b := range [][]byte{{1, 0, 25}, {1, 1, 25, 0, 0, 0}, {0x6d, 0, 25, 0, 0, 0}} {
		if _, err := ParseHistoryReply(b); err == nil {
			t.Errorf("%x accepted", b)
		}
	}
}

func TestRadonMetrics(t *testing.T) {
	one := uint16(1)
	m := (Reading{CO2: 400, RadonShort: &one, RadonLong: &one}).RadonMetrics()
	if len(m) != 2 {
		t.Fatalf("%v", m)
	}
}

func TestHistoryRefusedAndSeries(t *testing.T) {
	if _, err := ParseHistoryReply([]byte{1, 2}); !errors.Is(err, ErrHistoryRefused) {
		t.Fatalf("refusal: %v", err)
	}
	b := []byte{0x71, 0, 0x54, 0, 0, 0, 0, 1, 0, 2, 0, 100, 0, 100, 0}
	binary.LittleEndian.PutUint32(b[3:], 1_700_000_000)
	start, n, err := ParseSeriesReply(b)
	if err != nil || n != 100 || start.Unix() != 1_700_000_000 {
		t.Fatalf("%v %d %v", start, n, err)
	}
	if _, _, err := ParseSeriesReply(b[:14]); err == nil {
		t.Fatal("short reply accepted")
	}
}
