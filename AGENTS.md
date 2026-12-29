# btpolld: notes for agents

Forge rules (read first): @~/src/ci/FORGE.md

Pushes Bluetooth LE sensor readings with remote write, running on a Raspberry Pi Zero W near the sensors, pushing to a VictoriaMetrics on another host. Grew out of aird (the Wave Plus exporter; its repo is deleted). Siblings: `../kasad`, `../emporiad`, `../comfortd`, `../breezyd`. Follow their conventions.

## Hard rules

- **This repo is public.** No device addresses (MACs), device or room names, or locations in commits, except the device names that give each line on the dashboard its fixed colour (the user accepted those, 2026-11-28). Test fixtures are invented. The real addresses live only on the host that runs it (`/etc/btpolld.toml`).
- Nearly read-only: read the Wave Plus's current-values characteristic; on its command characteristic `b42e2d06`, write the status query `6d` once a day and the history query `01` (with notifications on its history characteristic `b42e2fc2`) when history is wanted, and the series query `71 54 00` when the device refuses a history query as longer than it holds (the user agreed to all three, 2026-11-28). Do not send any other command without the user agreeing; never touch its `f000ffc0` service (TI firmware update, probably), and never send the commands that set its clock or flash its light. `docs/wave-plus.md` has what each command does. A SwitchBot thermometer is only listened to.
- Dependencies: `prometheus/client_golang` (only through `promwrite`), `godbus/dbus` and `BurntSushi/toml`. Ask before adding more.
- No HTTP server, no `/metrics`: the user wants it a simple standalone poller. `flake.nix` exposes `packages.default` (`btpolld`), `nixosModules.default` (`btpolld`), and the build apps (`build`, `build-pi`).
- **Dashboard: data only.** No dashed threshold or reference lines (no 0/5 C fridge line, no -18 C freezer line, no CO2/VOC/radon limits) and no decorations nobody asked for. Propose an extra in one line instead of adding it. The person who built the system knows the domain: do not explain basic facts, and read "why is X there" as a request to remove or change X.
- **The repo's dashboard is the source; live Grafana is downstream.** Change `grafana/btpolld.json` through a PR, then overwrite the live copy (uid `btpolld`) with the whole merged file, `${DS_PROMETHEUS}` replaced by the live Prometheus datasource's uid. Never edit the live copy first, and never patch it panel by panel. Edits made there are disposable: when the user points at one, carry it into the repo and push the file; anything else on live is overwritten.

## Layout

- `cmd/btpolld`: `--config` (default `/etc/btpolld.toml`, or `BTPOLLD_CONFIG`) and `--version`; everything else is in the file.
- `internal/config`: the TOML file, validated; devices are grouped by how they are read (`[poll]`, `[broadcast]`), a `type` fits one group, and errors never echo values (push URLs hold passwords). `[family.<type>] prefix` renames the `airthings`/`switchbot` part of the metric names for every device of that type (via `metric.Rename`); the default leaves the names alone, and the dashboard assumes the defaults. A device's `labels` table adds labels to its series (not `job`, `device` or `__*`). `deploy/btpolld.toml.example` is tested to load.
- `internal/poll`: the poll loop (Wave Plus, up to three attempts; on the read's connection, the status query if a day has passed since the last answer, once, a failure waiting for the next poll, and the history when wanted: `history.go` has the two modes, backfilling gaps in `read = "current"` and reading only the history, hourly, in `read = "history"`) and the thermometer listeners (every advertisement heard becomes samples at once; the Wave Plus listener forwards only its signal strength); pushes through a `Sink`.
- `internal/wave`, `internal/switchbot`: decode a device's data into `metric.Metric`s (names are the contract with the dashboard).
- `internal/bluez`: BlueZ over D-Bus: `Session` (find the adapter, scan if the device is unknown, connect, wait for `ServicesResolved`, run the caller's `Read`s (`ReadValue`), `Subscribe`s (`StartNotify`, a channel of the values that arrive) and `Command`s (subscribe, `WriteValue`, wait for the indication that starts with the command's byte), disconnect; a second connection straight after a disconnect is refused with `le-connection-abort-by-local`, so a status query shares the read's) and `Listen` (passive scan on its own bus connection). The pure parts are tested; the D-Bus calls are only exercised on a real host. Beware shadowing the `service` constant (`org.bluez`): a call to the wrong destination makes dbus-broker drop the connection with a bare `EOF`.
- `internal/promwrite`: remote write 1.0 by hand, identical in all the daemons (SPDX header aside); change the copies together.
- `grafana/btpolld.json`: importable dashboard; `internal/poll/dashboard_test.go` fails if it uses a metric btpolld does not push. Thermometers are grouped by a `kind` label set in the device's `labels` (`fridge`, `freezer` or `outside`), which picks their temperature chart; a thermometer without one goes on the Indoor chart with the Wave Plus. The Sensors now table and the humidity chart show every device. Charts are data only (no threshold lines). A device named in the fixed-colour overrides keeps its colour on every chart; other names get Grafana's palette.
- `docs/wave-plus.md`: the Wave Plus's GATT interface as far as it is known: the commands, the status reply (battery) and the hourly history records, checked against what btpolld read.
- `nix/module.nix`: NixOS module (`services.btpolld`); runs as its own system user with `LoadCredential` for `configFile` or a TOML generated from `settings`, optional `prometheus.enable` local remote-write target (no scrape job), and exit-status-3 BlueZ recovery.
- `deploy/btpolld.service`, `deploy/btpolld.toml.example`: systemd unit and example config for a Debian-style host.
- `deploy/rpiw/`, `docs/rpiw.md`: the host changes on the collector Pi (persistent journal, Wi-Fi power save off, the netwatch reboot timer), with install paths, rollback and what to read when it goes silent.

## Things learned

- BlueZ forgets devices it has not seen: `Connect` on an unknown path fails, so scan first (done in `bluez.discover`).
- A Wave Plus is weak at a distance; connections fail sometimes, hence the retries. A new reading only appears every 2.5 to 5 minutes. It reports radon as 0 for its first days; values above 16383 mean "none".
- The default BlueZ D-Bus policy lets any user talk to `org.bluez`, so the service runs as an unprivileged user with no extra group.
- A SwitchBot thermometer needs no connection: temperature and humidity are in every advertisement; the battery (service data) only arrives at a good signal.
- The collector Pi is a Pi Zero W (armv6l: `GOARCH=arm GOARM=6`, `nix run .#build-pi`), Raspberry Pi OS. Its Bluetooth is soft-blocked by default (`rfkill unblock bluetooth`). It hears the sensors about 20 dB better than the server did, which is why it exists.
- The scan can die silently: the controller stops scanning while bluetoothd still reports `Discovering=true` (btmon shows no advertising reports; Stop Discovery is answered "Rejected"), so bluetoothd never starts a new scan for any client and restarting btpolld does not help; restarting bluetoothd does. Hence `poll.ErrScanDead`, exit status 3 and the unit's `ExecStopPost`. bluetoothd can also stop answering while adverts still arrive: `GetManagedObjects` takes the whole 45 s read timeout (busctl gets it in about 2 s), so every Wave Plus read fails; that is `bluez.ErrUnresponsive`, and two in a row end the run with `poll.ErrBluezStuck` (also exit 3). Only that error counts, never a device being away, and the unit restarts bluetoothd at most every 30 minutes, so a dead device cannot cause a restart storm. Healthy, measured with btmon: about 200 reports/s from about 120 addresses; a SwitchBot thermometer advertises every 2.0 s and about 40% are heard at -82 dBm (longest gap 22 s); a Wave Plus every 0.5 s (longest gap 4 s).
- The Wave Plus keeps days of 5-minute history (temperature, humidity, pressure, CO2, VOC, light, and radon per hour) and sends it on request, one record per completed hour; it matched btpolld's reads exactly. Its timestamps come from the device's clock. Only complete hours are sent, so a gap ending in the current hour is asked for again once the device completes it, not at every poll. bluetoothctl does not print the history notifications (btmon shows them). Its counters and history restart with a battery change or a firmware update. VictoriaMetrics on bigthink has no deduplication, so at a device's first poll btpolld asks the receiver for its newest stored sample (`poll.Config.Stored`, promwrite's `Newest`, the oldest answer over all targets) and starts the history there: a restart pushes only what is missing. A push that times out on the Pi after the receiver took it is sent again, a duplicate sample; a backfill of days (512 fifteen-minute chunks) does that on a Pi Zero, so after one compare the sample count with the unique timestamps (`/api/v1/export`). A Wave Plus refuses (`01 02`) a history query for more hours than it holds; btpolld then asks `71 54 00` how many it holds and asks for those.
- Patching the live dashboard by JSONPath index (`$.panels[7].panels[6]`) goes wrong: a collapsed row holds its panels in its own `panels`, so live indices do not match the repo's flat list, and Grafana renumbers row ids on save. Push the whole file instead.
- Reach Grafana through its MCP server. Never read its token out of a client's config to call the API by hand.
- `btmon -w` still prints every frame to stdout: under `systemd-run` give it `StandardOutput=null`, or it floods the Pi's small journal (and drops frames, faking a dead scan).

## The collector keeps no state

The rule: the Pi is puny, the server is a 12-core i7, so btpolld forwards what it hears and the server judges it. Every advertisement of a `[broadcast]` device becomes samples stamped with when it was heard (about 0.2 a second for a thermometer), `interval` is only the push cadence, and the Wave Plus listener pushes `airthings_rssi_dbm` from each of its adverts. No change detection, no repeating a steady value, no staleness limit, no carrying a last value forward: do not add any. Decoders refuse nothing but data too short to parse (or a Wave Plus version byte they do not know): out-of-range humidity, a signal strength of 0 and the like go to the server as they came, and cleanup is the server's job (2026-11-26).

What `internal/poll` keeps for a Wave Plus's history (the gaps still to fill, the newest sample pushed) is bookkeeping of what was asked for, not values, and is lost on restart, which `backfill` covers.

BlueZ sends a property only when it changes, so `bluez.Listen` first seeds itself from the device's properties in `GetManagedObjects`; without it a steady reading (a thermometer in a fridge, a Wave Plus's fixed serial) is never heard after a restart. BlueZ also keeps the last service data, so the battery arrives with every advert once heard.

## CI

CI runs the lint, `go vet`, a `gofmt` check, `go test`, `go test -race`, and the NixOS `module` check in Nix's sandbox. When `go.mod` or `go.sum` change, update `vendorHash` in `flake.nix`: set it to `pkgs.lib.fakeHash`, push, and paste the `got: sha256-...` hash printed in the failing CI log.

## Commands

```sh
nix build                          # build btpolld package (result/bin/btpolld)
nix run .#build                    # build ./btpolld for the host platform
nix run .#build-pi                 # build static ./btpolld-arm for Raspberry Pi Zero (armv6)
nix run .#test-fast                # run ci-lint, go vet, and go test
nix develop -c go test -race ./... # run Go race tests directly in devShell
```
