# Host setup: rpiw

The collector Pi (Pi Zero W, Raspberry Pi OS) carries these changes to the stock OS. The files are in `deploy/rpiw/`; install them as root at the paths below. `deploy/btpolld.service` and `/etc/btpolld.toml` are covered in AGENTS.md.

| File in `deploy/rpiw/` | Installed at | Mode |
| --- | --- | --- |
| `50-persistent.conf` | `/etc/systemd/journald.conf.d/50-persistent.conf` | 644 |
| `50-wifi-powersave-off.conf` | `/etc/NetworkManager/conf.d/50-wifi-powersave-off.conf` | 644 |
| `netwatch` | `/usr/local/sbin/netwatch` | 755 |
| `netwatch.service` | `/etc/systemd/system/netwatch.service` | 644 |
| `netwatch.timer` | `/etc/systemd/system/netwatch.timer` | 644 |

Enable the timer with `systemctl enable --now netwatch.timer`.

## What each does

- **Persistent journal.** The OS default is volatile (`/usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf`). `Storage=persistent` with `SystemMaxUse=64M` makes `journalctl -b -1` work after a hang.
- **Wi-Fi power save off.** `wifi.powersave = 2` is "disabled" in NetworkManager.
- **netwatch.** A timer runs the script 5 minutes after boot and every 2 minutes after that. It pings the gateway (3 pings); after 5 failed checks in a row (10 minutes) it logs the Wi-Fi state and kernel messages, then reboots. The failure count is in `/run/netwatch.fails`. The reboot is intentional and approved. The gateway address is set at the top of the script.
- **Hardware watchdog.** On, with `RuntimeWatchdogSec=1min`.
- **Rollback.** `/usr/local/bin/btpolld.prev` holds the previous binary.
- **Network identity.** rpiw has a static DHCP lease and the name `rpiw.lan`, both set in the nixos-bigthink repo.

## When rpiw goes silent

Read `journalctl -b -1` and the netwatch output (`journalctl -u netwatch`) first. unpoller client metrics for the Pi's MAC show whether the Wi-Fi link was healthy to the end.
