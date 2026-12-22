# BlueRelief

Music appliance on a Radxa ROCK 4C+. Spotify Connect (raspotify) and AirPlay
(shairport-sync) both write `/run/BlueRelief/state.json`; `bluerelief-server`
serves it on `:8085` and controls both. Its one client is
[Incandenza](../Incandenza): a row on Home and a player page.

```
raspotify ─ spotify-event ─┐
                           ├─ state.json ─ bluerelief-server :8085 ─ BlueReliefClient ─ Incandenza
shairport ─ airplay-event ─┘                 │
                                             └─ Spotify Web API, shairport-sync's MPRIS bus
```

## API

Every request carries `Authorization: Bearer <device key>`, checked against
`~/.config/incandenza/devices.toml` for the service `music`. The contract is
Incandenza's `docs/devices.md`; `hub/devices.py` there puts the file here.

| Route | Does |
|---|---|
| `GET /v1/player` | source, track, position, volume, shuffle, repeat |
| `GET /v1/events` | the same as `player` events, on every change |
| `POST /v1/player/{play,pause,next,previous}` | `play` takes `{"context": uri}` or `{"tracks": [uri]}` to start something |
| `POST /v1/player/{volume,seek,shuffle,repeat}` | `{"percent"}`, `{"position_ms"}`, `{"on"}`, `{"mode": "off"\|"context"\|"track"}` |
| `GET /v1/library/{playlists,recent}` | the caller's own |
| `GET /v1/artwork` | AirPlay's current cover |
| `GET`, `POST`, `DELETE /v1/account`, `POST /v1/account/login` | the caller's Spotify account |

`BlueReliefClient/` is that wire in Swift, and the only thing that speaks it.

**Accounts.** Each device key connects its own Spotify account from the app;
`/var/lib/BlueRelief/accounts.json` holds them by the key's name. Play, pause,
skip, volume and the rest act as the account that has the speaker
(`session.user_name`), whoever asks; if nobody connected that one, as the
caller's. Playlists and starting something are always the caller's.

**One source at a time.** When AirPlay or Spotify takes the speaker, the server
pauses the other.

## Deploy

```sh
./scripts/deploy.sh
```

Pushes the branch, builds on the board, and installs and restarts only what
changed. Commit first. It will not restart a feature you have switched off, and
it restarts raspotify, which stops the music, only when its config changed.

## Tests

```sh
go test ./...
uv run python -m unittest discover -s tests   # the event scripts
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
| `WATCHDOG` | `on` `off` | no librespot unwedging probe |
| `SPOTIFY_CLIENT_ID` | app ID | empty = no accounts, no Spotify control |
| `SPOTIFY_DEVICE_NAME` | device name | must match `LIBRESPOT_NAME` |

Switches are systemd `ExecCondition=`, so an `off` feature is **skipped** at
boot — `inactive`, no process, no logs. That is correct, not broken.

Hand-editing works; follow with `sudo bluerelief-config apply`. The board's copy
is the only copy — a deploy creates it once from
`etc/BlueRelief/bluerelief.conf.example` and never overwrites it.

## Check

```sh
ssh BlueRelief bluerelief-status        # switches, services, API, state, resets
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

`bluerelief-status` reports the first four under **hang guards**; if the board
hangs again, that is the first thing to read.

## Patched librespot

`/usr/bin/librespot` on the board is a local build, not the one apt installed,
so `raspotify` is held and a reflash comes back without the fix. The patch is
`patches/librespot-track-uid.patch` and carries its own unit tests.

Spotify's mobile client selects a track with
`skip_to: {"track_uid": "<uid>", "track_uri": ""}`. Upstream's
`TryFrom<SkipTo> for PlayingTrack` tests `track_uri` first; the key is present
but empty, so it resolves `Uri("")`, matches nothing, and falls back to index 0
— or to a random track when shuffle is on. Every tap on a song in a playlist
played the wrong one, while the device stayed green in every diagnostic. The
patch treats an empty string as absent, which lets the `Uid` branch that already
worked actually get reached.

Rebuild on the board, against the commit raspotify ships:

```sh
git clone https://github.com/librespot-org/librespot.git ~/librespot-build
cd ~/librespot-build && git checkout 9c7d75615fc093bdcbdb29adbce3fed38c531852
git apply /path/to/patches/librespot-track-uid.patch
cargo build --jobs 4 --profile release --no-default-features \
  --features "alsa-backend pulseaudio-backend with-avahi rustls-tls-native-roots"
sudo install -m 755 -o root -g root target/release/librespot /usr/bin/librespot
sudo apt-mark hold raspotify && sudo systemctl restart raspotify
```

Those features are raspotify's, not librespot's defaults — the defaults swap in
rodio and native-tls and drop avahi. About 31 minutes on this board. The stock
binary is kept at `/var/lib/BlueRelief/librespot.stock`; restoring it and
`apt-mark unhold raspotify` reverts everything.

Upstream fixed it on `dev` in 53faaca (#1795, 2026-10-16), but no release has it
yet (newest is v0.8.0, checked 2026-10-30): keep the patch and the raspotify hold
until raspotify ships a librespot that contains 53faaca.
The symptom that it is gone: `Failed to resolve index by Some(Uri(""))` in the
journal on every tap.

## One-time setup

**The Spotify app** — at developer.spotify.com/dashboard, PKCE, redirect URI
`incandenza-spotify://callback`, Web API. In development mode only the accounts
under User Management can connect. Then
`ssh BlueRelief 'sudo bluerelief-config SPOTIFY_CLIENT_ID <id>'`.

**Device keys** — `uv run hub/devices.py list` in Incandenza copies the registry here.

**The first sign-in** — pick BlueRelief in Spotify once, on the home Wi-Fi.
librespot keeps the last account that did (`/var/lib/raspotify`), so restarts
and reboots come back signed in.

**AirPlay** — additive, runs alongside raspotify:

```sh
ssh BlueRelief
sudo apt install shairport-sync avahi-daemon dbus
sudo cp ~/BlueRelief/etc/shairport-sync/bluerelief-airplay.conf.example \
  /etc/shairport-sync.conf     # check output_device = "plughw:AUDIO,0"
sudo systemctl enable --now shairport-sync bluerelief-airplay-bridge
```

**Event bridge** — `scripts/install-event-bridge.sh`, only on a freshly flashed
board. It rewrites `/etc/raspotify/conf` and bounces raspotify.

## Layout

```
cmd/bluerelief-server   the service
internal/               server · devices (keys) · accounts · spotify · airplay · state
BlueReliefClient/       the Swift client Incandenza links
bin/                    bluerelief-config · -status · -watchdog · -bootcause · spotify-event · airplay-event
etc/                    systemd units · bluerelief.conf.example · host tunables
scripts/                deploy.sh · install-event-bridge.sh
```
