# btpolld

Reads Bluetooth LE sensors through BlueZ and pushes every reading with remote
write (VictoriaMetrics, or Prometheus with its receiver on). It serves
nothing: no `/metrics`, no HTTP. Go; the dependencies are `godbus/dbus`,
`BurntSushi/toml` and, through the shared `promwrite` package, `prometheus/client_golang`.

## Devices

Each kind of device is known to the code: how to read it and what it
reports. You name the ones you have in the config file, in the section for how
they are read.

| `type` | Device | Section | How |
|---|---|---|---|
| `wave-plus` | Airthings Wave Plus | `[poll]` | connect, read the current values, disconnect, every 15 minutes (or its history, once an hour); fill gaps from its history; once a day also ask for its status (the battery) |
| `switchbot-thermometer` | SwitchBot thermometer | `[broadcast]` | listen for its advertisements (no connection); forward every advertisement heard as samples, pushed every minute |

A device has to be polled when its advertisements do not carry its values (the
Wave Plus advertises only its serial number); one that does is listened to,
which costs it nothing.

```text
airthings_co2_ppm airthings_voc_ppb airthings_temperature_celsius
airthings_humidity_percent airthings_pressure_hpa airthings_light
airthings_radon_short_term_bq_m3 airthings_radon_long_term_bq_m3   (absent until the device has one)
airthings_rssi_dbm                (signal strength at the host, from its advertisements)
airthings_battery_volts           (once a day)

switchbot_temperature_celsius switchbot_humidity_percent
switchbot_dew_point_celsius switchbot_absolute_humidity_g_m3 switchbot_vapor_pressure_deficit_kpa   (computed)
switchbot_battery_percent    (absent until the device sends it)
switchbot_rssi_dbm           (signal strength at the host)
```

Names start with `airthings_` or `switchbot_`. Set `prefix` in a
`[family.<type>]` table to change that part for every device of one type
(`prefix = "wave"` gives `wave_co2_ppm`); leave it out and the names are as
above. The dashboard in `grafana/` uses the defaults, so edit its queries if
you change them. To tell devices of one type apart, each already has its
`device` label; a device can also carry extra labels (`labels = { room = "den" }`).

Every series carries `job` (`job` in the config, default `btpolld`) and `device`. A device
that cannot be read or heard simply has no sample: a gap, not a flat line.

## Running

```sh
btpolld --config /etc/btpolld.toml
```

`push` is a list of remote write URLs; credentials may go in the URL
(`http://user:password@host:8428`), so keep the file readable by btpolld alone.
`interval` is set per section, and a device can override it. The host needs
BlueZ running. Errors never repeat what the file says.

### Config

`/etc/btpolld.toml` (also in `deploy/btpolld.toml.example`; the addresses are invented):

```toml
# btpolld config. Install as /etc/btpolld.toml, owned by root and readable by
# the btpolld user only (chmod 0640, chgrp btpolld): a push URL may hold a
# password. The addresses below are invented.

# Where to push, as remote write base URLs (VictoriaMetrics, or Prometheus with
# its receiver on). One is the usual case; with several, each gets everything.
# Credentials may go in the URL: http://user:password@host:8428
push = ["http://metrics.example:8428"]

# The `job` label on every pushed series. Optional.
job = "btpolld"

# Devices we connect to: read the current values, disconnect. A connection
# costs the device's battery and fails now and then (it is retried), so poll
# no faster than the device updates.
#
# A Wave Plus also keeps days of five-minute history. With read = "current"
# (the default) btpolld fills gaps from it: at start, what the receiver lacks
# of the last `backfill` (it is asked for its newest sample), and after missed
# polls, the time missed. With read = "history" it reads the
# history instead, once an hour as the device completes the hour: every
# five-minute sample, from one connection an hour, but up to an hour late
# (radon still comes from the current values). `interval` does nothing then.
[poll]
interval = "15m"                # default for every device in this section
read = "current"                # or "history"; a device may set its own
backfill = "24h"                # the most history fetched at start (Go units: "144h", not "6d")

  [[poll.device]]
  name = "den"                  # becomes the `device` label
  type = "wave-plus"            # Airthings Wave Plus
  mac  = "AA:BB:CC:00:11:01"

  [[poll.device]]
  name = "loft"
  type = "wave-plus"
  mac  = "AA:BB:CC:00:11:02"
  interval = "10m"              # overrides the section default
  # labels = { room = "loft" }  # extra labels on this device's series

# Devices that broadcast their values: we only listen, never connect.
# Every advertisement heard becomes samples, stamped with when it was heard,
# so a steady reading plots as a line and a silent device as a gap. btpolld
# remembers nothing and filters nothing; `interval` is how often what has been
# heard is pushed.
[broadcast]
interval = "1m"

  [[broadcast.device]]
  name = "probe"
  type = "switchbot-thermometer"
  labels = { kind = "fridge" }  # the dashboard's chart: fridge, freezer, outside
  mac  = "AA:BB:CC:00:11:03"

# Metric names start with a prefix per device type. These are the defaults, so
# this section can be left out; set one to rename every device of that type
# (wave-plus = "wave" gives wave_co2_ppm, ...).
# [family.wave-plus]
# prefix = "airthings"
# [family.switchbot-thermometer]
# prefix = "switchbot"
```

### systemd

`deploy/btpolld.service`:

```ini
# systemd unit for btpolld on a plain Linux host with BlueZ (Raspberry Pi OS,
# Debian). Copy deploy/btpolld.toml.example to /etc/btpolld.toml, fill it in,
# and make it readable by btpolld alone (it may hold a push password):
#
#   useradd --system btpolld
#   install -m 0755 btpolld /usr/local/bin/
#   install -m 0640 -g btpolld btpolld.toml.example /etc/btpolld.toml
#
[Unit]
Description=Bluetooth LE sensors to remote write
Wants=bluetooth.service
After=bluetooth.service network-online.target
Wants=network-online.target

[Service]
User=btpolld
ExecStart=/usr/local/bin/btpolld --config /etc/btpolld.toml
Restart=on-failure
RestartSec=30s
# Exit status 3: bluetoothd is stuck, and only restarting it clears that.
# Either the scan is dead (no device heard for 3 minutes: the controller
# stopped scanning while bluetoothd believes it is scanning), or bluetoothd
# left two reads in a row unanswered. bluetoothd is restarted at most once per
# 30 minutes, so a device that is really gone cannot keep restarting it; "+"
# runs this as root.
ExecStopPost=+/bin/sh -c 'test "$$EXIT_STATUS" = 3 || exit 0; \
  up=$$(systemctl show -P ActiveEnterTimestampMonotonic bluetooth.service); \
  age=$$(( $$(cut -d. -f1 /proc/uptime) - up / 1000000 )); \
  if [ "$$age" -ge 1800 ]; then echo "restarting bluetoothd"; systemctl --no-block restart bluetooth.service; \
  else echo "bluetoothd restarted $${age}s ago; not again yet"; fi'
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=true
LockPersonality=true
MemoryDenyWriteExecute=true
SystemCallFilter=@system-service
SystemCallFilter=~@privileged

[Install]
WantedBy=multi-user.target
```

`nix run .#build-pi` makes a static binary for a Raspberry Pi Zero (armv6).
`grafana/btpolld.json` is an importable dashboard: Indoor, Outdoor, Fridges and
Freezers temperature charts, a table of every sensor now (temperature, time
since its last reading, battery, signal), humidity, the Wave Plus's air quality
and, folded away, signal strength. It sorts thermometers by a `kind` label:
give each one `labels = { kind = "fridge" }` (or `"freezer"`, `"outside"`) in
the config to put it on that chart; one without goes on Indoor.

### NixOS

Add `btpolld` as a flake input and import `inputs.btpolld.nixosModules.default`:

```nix
{
  imports = [ inputs.btpolld.nixosModules.default ];

  hardware.bluetooth.enable = true;
  services.btpolld = {
    enable = true;
    prometheus.enable = true; # pushes to local VictoriaMetrics or Prometheus
    settings = {
      poll = {
        interval = "15m";
        device = [
          {
            name = "den";
            type = "wave-plus";
            mac = "AA:BB:CC:00:11:01";
          }
        ];
      };
      broadcast = {
        interval = "1m";
        device = [
          {
            name = "probe";
            type = "switchbot-thermometer";
            labels.kind = "fridge";
            mac = "AA:BB:CC:00:11:03";
          }
        ];
      };
    };
  };
}
```

Values in `settings` are world-readable in the Nix store. If a push URL carries
credentials, set `services.btpolld.configFile` instead (loaded via systemd
`LoadCredential`, so root-only files work without loosening permissions). When
using Prometheus, enable `--web.enable-remote-write-receiver` in
`services.prometheus.extraFlags`. Because btpolld serves no `/metrics`, the
module registers no scrape job.

## Example: a Pi as a remote collector

Bluetooth LE reaches a few metres. The host that stores the metrics is often
not within that range of the sensors, or is not on the same network at all
(a server in the cloud). So run btpolld on something small that is near them
(a Raspberry Pi Zero W is enough) and let it push over the network:

```text
sensors ~~BLE~~> Pi running btpolld ---remote write---> VictoriaMetrics
                                                        (home server, or in the cloud)
```

The Pi keeps nothing but the config file and a queue of the last few hours of
samples, which it resends if the receiver is unreachable. In one setup the server's own adapter heard a Wave Plus at -84 dBm and a
SwitchBot thermometer at -96 dBm (too weak for the thermometer's battery
reports); the Pi heard them at -64 and -74 dBm, about 20 dB better.

- On a trusted LAN a receiver without authentication is workable: firewall it
  to the LAN and let the Pi push to its address.
- Across the internet put TLS and authentication in front of the receiver
  (a reverse proxy with basic auth), and give the Pi the credentials in the URL:
  `push = ["https://user:password@metrics.example.com"]`. Keep
  `/etc/btpolld.toml` readable by btpolld alone.
- Build for the Pi with `nix run .#build-pi` (armv6, static, so one file to copy),
  install the unit from `deploy/`, and `rfkill unblock bluetooth` if Raspberry
  Pi OS has it blocked.

## Protocols

**Wave Plus**: service `b42e1c08-ade7-11e4-89d3-123b93f75cba`, characteristic
`b42e2a68-ade7-11e4-89d3-123b93f75cba`, 20 bytes: version, humidity in half
percent, light, one unused byte, then little-endian uint16: radon short-term,
radon long-term, temperature in hundredths of a degree, pressure in fiftieths
of a hPa, CO2, VOC and two unused. Radon above 16383 means none yet. The device
only updates every few minutes. Once a day btpolld writes the status query
`6d` to the command characteristic `b42e2d06-ade7-11e4-89d3-123b93f75cba` and
takes the battery from the reply. The device also keeps days of five-minute
history, one record per hour, sent on request as notifications from
`b42e2fc2-ade7-11e4-89d3-123b93f75cba`; btpolld fills gaps from it, or reads
it instead of the current values. Both are in `docs/wave-plus.md`.

**SwitchBot thermometer**: manufacturer data (company 0x0969) is the six
address bytes, two status bytes, then temperature tenths (low four bits),
whole degrees (low seven bits; the top bit is set when not below zero) and
humidity (low seven bits). Service data under `fd3d` is a type byte, a status
byte and the battery percentage (low seven bits). The scan runs on its own
D-Bus connection so it does not disturb a Wave Plus read. Dew point, absolute
humidity and vapour-pressure deficit are computed (Magnus) and match the
vendor's app. Only an indoor/outdoor thermo-hygrometer has been checked.
