package wave

import "testing"

// status is an invented reply to StatusQuery with the battery at 2.95 V.
func status() []byte {
	b := make([]byte, 30)
	b[0] = StatusQuery
	b[26], b[27] = 0x86, 0x0b // 2950 mV
	return b
}

func TestParseStatus(t *testing.T) {
	s, err := ParseStatus(status())
	if err != nil {
		t.Fatal(err)
	}
	if s.BatteryVolts != 2.95 {
		t.Fatalf("battery %v", s.BatteryVolts)
	}
	if m := s.Metrics(); len(m) != 1 || m[0].Name != "airthings_battery_volts" || m[0].Value != 2.95 {
		t.Fatalf("metrics %v", m)
	}
}

func TestParseStatusRefuses(t *testing.T) {
	other, failed := status(), status()
	other[0] = 0x66
	failed[1] = 1
	for name, raw := range map[string][]byte{"short": status()[:29], "other command": other, "error status": failed} {
		if _, err := ParseStatus(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
