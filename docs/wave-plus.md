# Airthings Wave Plus over Bluetooth LE

What is known of the Wave Plus's GATT interface, from the projects in
`PRIOR_ART.md` and from trying it on one device (model 2930, BLE firmware
G-BLE-2.2.3, hardware REV A) in November 2026. Airthings publishes none of
this beyond the current-values layout.

## Characteristics

Service `b42e1c08-ade7-11e4-89d3-123b93f75cba` holds three:

| UUID | Properties | Use |
|---|---|---|
| `b42e2a68-…` | read | current values, 20 bytes (the README has the layout) |
| `b42e2d06-…` | write, write without response, indicate | commands ("access control point") |
| `b42e2fc2-…` | notify | history records |

(The full UUIDs end `-ade7-11e4-89d3-123b93f75cba`.) There is also the
standard device information service (model `2a24`, firmware `2a26`, hardware
`2a27`, manufacturer `2a29`) and a TI service `f000ffc0-0451-4000-b000-000000000000`
that is probably for firmware updates: leave it alone.

## Commands

Enable indications on `b42e2d06`, write the command to it, and the reply
arrives as an indication on it: the command's first byte, a status byte (0 for
success), then the payload, little-endian. The MTU BlueZ negotiates (247) fits
every reply in one indication.

| Command | Reply payload | Verdict |
|---|---|---|
| `6d` | 28 bytes, below | **btpolld sends this once a day** |
| `71 54 00` | `54`, uint32 history series start (Unix time), uint16, uint16, uint16 record count, uint16 | read-only; **btpolld sends this when a history query is refused** (asked for more hours than held) |
| `01 02 00 00 00 hh 00 00 00` | uint32 records to come; then that many history records on `b42e2fc2` | **btpolld sends this to fill gaps, or hourly in history mode**; see History |
| `66 00` | the alert bands: humidity 25/30/60/70 %, radon, VOC 250/2000 ppb, CO2 800/1000 ppm, as bytes and uint16s | read-only; fixed settings |
| `72 01` and seven zeros | 4 bytes: major, minor, patch, build of the sensor chip's firmware | read-only; BLE firmware 1.3.0 and later |
| `67 08` | | pulses the ring light: not sent |
| `71 52 01 00 00 00` + uint32 time | | **sets the device's clock**: not sent |

### `6d`: status

| Offset | Size | Meaning |
|---|---|---|
| 0 | uint32 | seconds since the sampling cycle began; restarts with a new battery or firmware |
| 4 | uint8 | 2: the device type, as airthings-ble reads it |
| 5 | uint8 | live ambient light, on the current-values scale |
| 6 | uint16 | microcontroller firmware version (airthings-ble decodes it) |
| 8 to 23 | | not understood; mostly constant, the uint16 at 22 drifts by a few |
| 24 | uint16 | **battery, mV** |
| 26 | uint16 | not understood |

Two AA cells: about 3.2 V new. airthings-ble turns volts into a percentage with
a piecewise curve (3.0 V and above is 100 %, 2.8 V is 81 %, 2.6 V is 53 %, 2.5 V
is 28 %, 2.2 V is 5 %). btpolld pushes the volts (`airthings_battery_volts`);
the percentage is the dashboard's business.

## History

Enable notifications on `b42e2fc2` as well as indications on `b42e2d06`, then
send `01 02 00 00 00 hh 00 00 00` for the last `hh` hours (uint16). The reply
on `b42e2d06` counts one more hour than asked for; then one 230-byte
notification per hour, oldest first, arrives on `b42e2fc2` within a few
seconds. Only complete hours are sent. bluetoothctl does not print them; btmon
shows them.

Hours are counted from the series start that `71 54 00` reports, which is also
the start of the `6d` cycle. A record covers series start + record number ×
3600 s onward, in twelve 5-minute samples; sample `i` is the value for the five
minutes ending at series start + record × 3600 + (i + 1) × 300 s. The device
held at least 127 hours.

| Offset | Layout | Meaning |
|---|---|---|
| 0 | 8 × uint16 | small counts, not understood |
| 16 | 2 × uint16 | radon for the hour: two averages, close to (not equal to) the short-term and long-term values, Bq/m³ |
| 20 | 12 × uint16 | temperature, hundredths of a kelvin |
| 44 | 12 × uint8 | humidity, half percent |
| 56 | 12 × uint16 | pressure, fiftieths of a hPa |
| 80 | 12 × uint16 | CO2, ppm |
| 104 | 12 × (uint16, uint16, uint32) | a value close to CO2, VOC in ppb, and one not understood |
| 200 | 12 × uint8 | ambient light |
| 212 | 6 bytes | not understood |
| 218 | uint32 | series start, Unix time |
| 222 | 3 × uint16 | not understood, the battery in mV, not understood |
| 228 | uint16 | record number |

Checked against 24 hours that btpolld had read every 15 minutes: at every one
of the 56 reads, temperature, humidity, pressure, CO2, VOC and light were
exactly the history's value. A value read from the current values is the
sample of the five minutes ending up to five minutes earlier.

btpolld pushes each sample at its own time, under the current values' metric
names (radon aside: the history's two hourly values are not quite the
current values' short-term and long-term averages, so radon always comes from
the current values). With `read = "current"` it asks for history to fill gaps
(at start, what the receiver lacks of the last `backfill`, from its newest stored sample; after missed polls, the time missed); with
`read = "history"` it asks once an hour, two minutes after the device
completes an hour, for everything since the newest sample it pushed. Asking
for more hours than the device holds is harmless: it sends what it has.
