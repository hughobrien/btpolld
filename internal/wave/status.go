package wave

import (
	"encoding/binary"
	"fmt"

	"github.com/hughobrien/btpolld/internal/metric"
)

// Command is the Wave Plus's command characteristic ("access control point"):
// a command is written to it and the reply comes back as an indication on it,
// starting with the command's first byte and a status byte (0 for success).
// docs/wave-plus.md lists the commands known.
const Command = "b42e2d06-ade7-11e4-89d3-123b93f75cba"

// StatusQuery is the one-byte command that asks for the device's status: the
// battery voltage among it. Home Assistant (airthings-ble) and ESPHome send
// the same.
const StatusQuery = 0x6d

// Status is what the reply to StatusQuery is understood to hold.
type Status struct {
	BatteryVolts float64
}

// ParseStatus decodes the reply to StatusQuery: 0x6d, a status byte, then 28
// bytes, the battery in millivolts at 24 (little-endian uint16).
func ParseStatus(b []byte) (Status, error) {
	if len(b) < 30 {
		return Status{}, fmt.Errorf("wave plus status: %d bytes, want 30", len(b))
	}
	if b[0] != StatusQuery || b[1] != 0 {
		return Status{}, fmt.Errorf("wave plus status: reply starts %x", b[:2])
	}
	return Status{BatteryVolts: float64(binary.LittleEndian.Uint16(b[26:])) / 1000}, nil
}

// Metrics are the series a status becomes.
func (s Status) Metrics() []metric.Metric {
	return []metric.Metric{{Name: "airthings_battery_volts", Value: s.BatteryVolts}}
}
