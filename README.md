# BlueRelief

Music appliance on a Radxa ROCK 4C+: Spotify Connect ([Spotify
Soloist](https://developer.spotify.com/documentation/soloist)) and AirPlay
(shairport-sync), mixed by PipeWire. `bluerelief-server` on `:8085` shows and
controls both. Its one client is [Incandenza](../Incandenza): a row on Home and
a player page.

```
a Soloist each ── WebSocket on 127.0.0.1 ─┐
                                          ├─ bluerelief-server :8085 ─ BlueReliefClient ─ Incandenza
shairport-sync ── MPRIS on the system bus ┘   │
                                              └─ Spotify Web API (libraries)
```

## API

Every request carries `Authorization: Bearer <device key>`, checked against
`~/.config/incandenza/devices.toml` for the service `music`. The contract is
Incandenza's `docs/devices.md`; `hub/devices.py` there puts the file here.

| Route | Does |
|---|---|
| `GET /v1/player` | source, whose it is (`person`) or which phone sends it (`sender`), track, position and its `speed`, volume, shuffle, repeat; `ready` when the caller's own Spotify is signed in on the speaker |
| `GET /v1/events` | the same as `player` events, whenever what a phone shows by itself is no longer right |
| `POST /v1/speaker` | gives the speaker to the caller's own Spotify, and answers once it plays there: what they last had, or else their recent songs; `{"choose": true}` when they first have to choose BlueRelief in Spotify |
| `DELETE /v1/speaker` | stops the caller's own Spotify there and lets the speaker go; it stays signed in |
| `POST /v1/player/{play,pause,next,previous}` | `play` takes `{"context": uri}` or `{"tracks": [uri]}` to start something, which gives the caller the speaker |
| `POST /v1/player/{volume,seek,shuffle,repeat}` | `{"percent"}`, `{"position_ms"}`, `{"on"}`, `{"mode": "off"\|"context"\|"track"}` |
| `GET /v1/library/{playlists,recent}` | the caller's own |
| `GET /v1/artwork` | AirPlay's current cover |
| `GET`, `POST`, `DELETE /v1/account`, `POST /v1/account/login` | the caller's Spotify account, and the day it has to be connected again (`until`) |
| `POST /v1/account/token` | the caller's Spotify access token, for Incandenza's DJ; `{"refused"}` names one Spotify turned down |

`BlueReliefClient/` is that wire in Swift, and the only thing that speaks it.

**A Spotify each.** Everyone in `SPOTIFY_PEOPLE` has a Soloist of their own, all
called BlueRelief, each signed in to its person's account for good, so nobody has
to hand the speaker over. Spotify signs one in when BlueRelief is chosen in its
app on the home Wi-Fi, once. Until then that Soloist is on the network for as long
as it takes. From then on it is off the network and in its own account's list of
devices, at home and away: they all have one name and one device ID, and a phone
that finds two cannot tell them apart. An account that has one is signed out of
any other it picks.

**Accounts.** Connecting one in the app is for that person's playlists and for
Incandenza's DJ, which plays and keeps songs as them:
`/var/lib/BlueRelief/accounts.json` holds the accounts by device key name. Spotify
ends each connection after 180 days. An account connected before a permission was
added to `scopes` has to connect again.

**One source at a time.** When music sounds from AirPlay or someone's Spotify, the
server pauses the others; choosing BlueRelief with a paused song stops nobody.
Anyone with a device key can pause, skip and turn up what plays. Someone else's
Spotify that is paused is out of the way: the caller sees their own. Only the one
who paused it still has it before them and can play it on, for 15 minutes, or until
it plays again, another source starts or it leaves the speaker.

**One level.** Every Spotify has a volume of its own, and sends it along when it
takes the speaker. The server sets it back to the level the speaker has.

## Deploy

```sh
./scripts/deploy.sh
```

Pushes the branch, builds on the board, and installs and restarts only what
changed. Commit first. It will not start a feature you have switched off, and it
restarts Spotify or AirPlay, which stops the music, only when their own files
changed. AirPlay is built on the first deploy, and on one with a newer version of
it, which takes some minutes.

## Tests

```sh
go test ./...
uv run python -m unittest discover -s tests   # bin/
swift test --package-path BlueReliefClient
```

## Feature switches

Every feature is one key in `/etc/BlueRelief/bluerelief.conf` **on the board**.

```sh
ssh BlueRelief bluerelief-config                      # what's on
ssh BlueRelief 'sudo bluerelief-config AIRPLAY off'   # set + apply
```

| Key | Values | `off` means |
|---|---|---|
| `SPOTIFY` | `on` `off` | no Spotify Connect |
| `AIRPLAY` | `on` `off` | no AirPlay receiver |
| `SPOTIFY_CLIENT_ID` | app ID | empty = no accounts, no libraries |
| `SPOTIFY_DEVICE_NAME` | device name | |
| `SPOTIFY_PEOPLE` | device key names, with spaces between | empty = no Spotify Connect |

Switches are systemd `ExecCondition=`, so an `off` feature is **skipped** at
boot — `inactive`, no process, no logs. That is correct, not broken. Someone taken
out of `SPOTIFY_PEOPLE` stops at once, and is still signed in when they are back.

Hand-editing works; follow with `sudo bluerelief-config apply`. The board's copy
is the only copy — a deploy creates it once from
`etc/BlueRelief/bluerelief.conf.example` and never overwrites it.

## Check

```sh
ssh BlueRelief bluerelief-status        # switches, services, API, Spotify, resets
ssh BlueRelief bluerelief-spotify            # everyone's status
ssh BlueRelief bluerelief-spotify ding now   # any `soloist ctl` command: status, trace, pause ...
ssh BlueRelief 'sudo journalctl -u bluerelief-server -n 50'
```

## Host tunables

Board-level files the deploy syncs alongside the units. They are not features,
have no switch, and a reflashed board comes back without them — which is the
state the board was in when it hung twice in silence.

| File | Fixes |
|---|---|
| `etc/tmpfiles.d/rk3399-clocks.conf` | pins DDR at 328 MHz and caps the A72 pair at 1008 MHz — RK3399 DDR scaling switches clocks from ATF and hangs the SoC with nothing in the log; 328 MHz is where the governor already sat for 99% of uptime, and runs 6 °C cooler than pinning at the 666 MHz ceiling |
| `etc/systemd/system.conf.d/10-watchdog.conf` | arms the dw_wdt, so a hang costs a 60 s reboot instead of lasting until someone notices |
| `etc/systemd/journald.conf.d/10-sync.conf` | 10 s journal fsync — the 5 m default drops exactly the window that would explain a hang |
| `etc/systemd/system/wifi-regdomain.service` | `iw reg set GB` — cfg80211 is built into this kernel, so `modprobe.d` never reaches it and the board boots as regdomain 00 |
| `etc/NetworkManager/conf.d/20-wifi-powersave.conf` | Broadcom SDIO power save off — it cost 40 ms of median latency and read as a flaky link |
| `etc/apt/apt.conf.d/20auto-upgrades` | Debian's fixes every morning, from `unattended-upgrades`; the kernel is Radxa's and stays as it is |

`bluerelief-status` reports the first four under **hang guards**; if the board
hangs again, that is the first thing to read.

## Soloist

Spotify's own Connect client replaced librespot on 2026-12-22, because Spotify
refuses some accounts their audio keys in librespot
([#1649](https://github.com/librespot-org/librespot/issues/1649)): the speaker
connected and stayed silent.

- It needs glibc 2.38 and the board has 2.36, so `bin/bluerelief-spotify` runs it
  in a Debian 13 folder, `/var/lib/soloist/root`.
- A build stops working 90 days after Spotify made it.
  `bluerelief-spotify-update.timer` installs the newest each morning, unless a
  song is playing on the speaker, and Debian's fixes in that folder.
- One API key serves everyone, and opens only under the device ID it was saved
  with, so all share that too. `/var/lib/soloist/people` holds the sign-ins, which
  come back after a restart.

## AirPlay

shairport-sync, and nqptp, the clock that AirPlay 2 keeps time by. Debian 12 has
only the first, from 2021, so the deploy builds both with
`scripts/install-shairport.sh`. A newer one is a version and a checksum there.

- It listens on TCP 7000 and UDP 319 and 320, and on a few that the kernel picks
  while a phone plays.
- When phones list it as "BlueRelief AirPlay (Classic)", it came up without nqptp,
  as AirPlay 1 on TCP 5000: `systemctl status nqptp`.
- `busctl --system introspect org.mpris.MediaPlayer2.ShairportSync /org/mpris/MediaPlayer2`
  shows what the server reads.

## One-time setup

**Go** — in `/usr/local/go`, from go.dev/dl. It fetches the version `go.mod` names.

**The Spotify app** — at developer.spotify.com/dashboard, PKCE, redirect URI
`incandenza-spotify://callback`, Web API. On the Personal tier its owner, who needs
Premium, and up to five people under User Management can connect. Then
`ssh BlueRelief 'sudo bluerelief-config SPOTIFY_CLIENT_ID <id>'`.

**Device keys** — `uv run hub/devices.py list` in Incandenza copies the registry here.

**Spotify** — on the board after the first deploy, in `~/BlueRelief`:

```sh
./scripts/install-soloist.sh
bluerelief-spotify key     # "Spotify Soloist API Key" in the dashboard, Premium
sudo bluerelief-config SPOTIFY_PEOPLE ding            # ding chooses BlueRelief in Spotify
sudo bluerelief-config SPOTIFY_PEOPLE "ding sienna"   # then she does
```

## Layout

```
cmd/bluerelief-server   the service
internal/               server · devices (keys) · accounts · soloist · airplay · spotify (Web API) · state
BlueReliefClient/       the Swift client Incandenza links
bin/                    bluerelief-config · -status · -spotify · -bootcause
etc/                    systemd units · bluerelief.conf.example · shairport-sync.conf · host tunables
scripts/                deploy.sh · install-shairport.sh · install-soloist.sh · find_speaker.py
```
