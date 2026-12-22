#!/bin/sh
set -eu

# Push the current branch, then ssh the board to fetch, build and sync every
# artifact, restarting only the units whose files changed. Commit first: what
# is not committed is not deployed.

remote_host="${BLUERELIEF_ROCK_HOST:-BlueRelief}"
remote_dir="${BLUERELIEF_ROCK_DIR:-/home/ding/BlueRelief}"
branch="$(git branch --show-current)"
origin_url="$(git config --get remote.origin.url)"

if [ -z "$branch" ] || [ -z "$origin_url" ]; then
  echo "Run this on a branch of a checkout that has an origin." >&2
  exit 1
fi
if [ -n "$(git status --porcelain)" ]; then
  echo "Not deployed, because not committed:"
  git status --short
fi
git push origin "$branch"

# Heredoc is single-quoted; branch / remote_dir come in via the ssh env preamble.
ssh "$remote_host" "branch='$branch' remote_dir='$remote_dir' origin_url='$origin_url' sh -s" <<'REMOTE'
set -eu
export PATH=/usr/local/go/bin:$PATH

if [ ! -d "$remote_dir/.git" ]; then
  mkdir -p "$(dirname "$remote_dir")"
  if [ -d "$remote_dir" ]; then
    rmdir "$remote_dir" 2>/dev/null || {
      echo "$remote_dir exists but is not a git repo and is not empty." >&2
      echo "Move it aside, then rerun this script." >&2
      exit 1
    }
  fi
  git clone "$origin_url" "$remote_dir"
fi

cd "$remote_dir"
git fetch origin "$branch"
git checkout -B "$branch" "origin/$branch"

echo "Building bluerelief-server..."
go build ./cmd/bluerelief-server

restart_server=0
restart_airplay_bridge=0
restart_watchdog=0
restart_raspotify=0
restart_shairport=0
reload_systemd=0

# Returns 0 if it actually installed, 1 if dst already matched src.
sync_file() {
  src=$1; dst=$2; mode=$3
  if [ ! -f "$src" ]; then
    echo "  ! missing source: $src" >&2
    return 1
  fi
  if sudo cmp -s "$src" "$dst" 2>/dev/null; then
    return 1
  fi
  sudo install -D -m "$mode" "$src" "$dst"
  echo "  → $dst"
  return 0
}

echo "Syncing programs..."
if sync_file bluerelief-server /usr/local/bin/bluerelief-server 0755; then restart_server=1; fi
# librespot runs spotify-event afresh for each event, so a new one needs no restart.
for f in bin/*; do
  [ -e "$f" ] || continue
  name=$(basename "$f")
  if sync_file "$f" "/usr/local/bin/$name" 0755; then
    case "$name" in
      airplay-event) restart_airplay_bridge=1 ;;
      bluerelief-watchdog) restart_watchdog=1 ;;
    esac
  fi
done

echo "Syncing systemd units..."
for unit in etc/systemd/system/*.service etc/systemd/system/*.timer; do
  [ -e "$unit" ] || continue
  name=$(basename "$unit")
  if sync_file "$unit" "/etc/systemd/system/$name" 0644; then
    reload_systemd=1
    case "$name" in
      bluerelief-server.service) restart_server=1 ;;
      bluerelief-airplay-bridge.service) restart_airplay_bridge=1 ;;
      bluerelief-watchdog.service|bluerelief-watchdog.timer) restart_watchdog=1 ;;
    esac
  fi
done

echo "Syncing systemd drop-ins..."
# raspotify.service and shairport-sync.service belong to apt, so their feature
# switch lives in a drop-in rather than in a unit file we own.
for dropin in etc/systemd/system/*.service.d/*.conf; do
  [ -e "$dropin" ] || continue
  rel=${dropin#etc/systemd/system/}
  if sync_file "$dropin" "/etc/systemd/system/$rel" 0644; then
    reload_systemd=1
    case "$rel" in
      raspotify.service.d/*)      restart_raspotify=1 ;;
      shairport-sync.service.d/*) restart_shairport=1 ;;
    esac
  fi
done

echo "Syncing runtime tmpfiles..."
raspotify_user=$(systemctl show -p User --value raspotify.service 2>/dev/null || true)
if [ -z "$raspotify_user" ]; then
  raspotify_user=root
fi
tmpfiles_tmp=$(mktemp)
{
  printf 'd /run/BlueRelief 0755 %s %s -\n' "$raspotify_user" "$raspotify_user"
  printf 'p /run/BlueRelief/airplay-metadata 0666 root root -\n'
} > "$tmpfiles_tmp"
if sudo cmp -s "$tmpfiles_tmp" /etc/tmpfiles.d/bluerelief.conf 2>/dev/null; then
  rm -f "$tmpfiles_tmp"
else
  sudo install -D -m 0644 "$tmpfiles_tmp" /etc/tmpfiles.d/bluerelief.conf
  rm -f "$tmpfiles_tmp"
fi
sudo systemd-tmpfiles --create /etc/tmpfiles.d/bluerelief.conf

echo "Syncing runtime config..."
sudo install -d -m 0755 /etc/BlueRelief
# /etc/BlueRelief/bluerelief.conf is the board's feature state: created once,
# never overwritten.
if [ ! -f /etc/BlueRelief/bluerelief.conf ]; then
  sudo install -m 0644 etc/BlueRelief/bluerelief.conf.example /etc/BlueRelief/bluerelief.conf
  echo "  → /etc/BlueRelief/bluerelief.conf (new; set SPOTIFY_CLIENT_ID)"
fi
if sudo test -f /etc/raspotify/conf; then
  raspotify_tmp=$(mktemp)
  sudo cp /etc/raspotify/conf "$raspotify_tmp"
  if grep -Eq '^[[:space:]]*#?[[:space:]]*LIBRESPOT_NAME=' "$raspotify_tmp"; then
    sed -i -E 's|^[[:space:]]*#?[[:space:]]*LIBRESPOT_NAME=.*|LIBRESPOT_NAME="BlueRelief"|' "$raspotify_tmp"
  else
    printf '\nLIBRESPOT_NAME="BlueRelief"\n' >> "$raspotify_tmp"
  fi
  if grep -Eq '^[[:space:]]*#?[[:space:]]*LIBRESPOT_ONEVENT=' "$raspotify_tmp"; then
    sed -i -E 's|^[[:space:]]*#?[[:space:]]*LIBRESPOT_ONEVENT=.*|LIBRESPOT_ONEVENT="/usr/local/bin/spotify-event"|' "$raspotify_tmp"
  else
    printf 'LIBRESPOT_ONEVENT="/usr/local/bin/spotify-event"\n' >> "$raspotify_tmp"
  fi
  # Keep the last sign-in, so a restart or a reboot does not leave the speaker
  # out of everyone's Spotify until someone at home picks it again.
  sed -i -E 's|^[[:space:]]*(LIBRESPOT_DISABLE_CREDENTIAL_CACHE=.*)|#\1|' "$raspotify_tmp"
  if sudo cmp -s "$raspotify_tmp" /etc/raspotify/conf; then
    rm -f "$raspotify_tmp"
  else
    sudo install -m 0644 "$raspotify_tmp" /etc/raspotify/conf
    rm -f "$raspotify_tmp"
    restart_raspotify=1
  fi
fi
if sudo test -f /etc/shairport-sync.conf; then
  shairport_tmp=$(mktemp)
  sudo cp /etc/shairport-sync.conf "$shairport_tmp"
  sed -i -E 's|^[[:space:]]*name[[:space:]]*=.*|  name = "BlueRelief AirPlay";|' "$shairport_tmp"
  sed -i -E 's|^[[:space:]]*pipe_name[[:space:]]*=.*|  pipe_name = "/run/BlueRelief/airplay-metadata";|' "$shairport_tmp"
  if sudo cmp -s "$shairport_tmp" /etc/shairport-sync.conf; then
    rm -f "$shairport_tmp"
  else
    sudo install -m 0644 "$shairport_tmp" /etc/shairport-sync.conf
    rm -f "$shairport_tmp"
    restart_shairport=1
  fi
fi

if [ "$reload_systemd" = 1 ]; then
  echo "systemctl daemon-reload"
  sudo systemctl daemon-reload
  sudo systemctl enable \
    bluerelief-server.service \
    bluerelief-airplay-bridge.service \
    bluerelief-watchdog.timer \
    bluerelief-bootcause.service \
    wifi-regdomain.service
fi
# A oneshot that stays active, so this records the current boot on the first
# deploy and is a no-op on every later one.
sudo systemctl start bluerelief-bootcause.service

echo "Syncing host tunables..."
# Not BlueRelief features: RK3399 and Broadcom-WiFi fixes a reflashed board
# comes back without. Two silent SoC hangs (2026-08-30, 2026-09-01) left no
# kernel output and nothing to reboot the board. The DDR pin and the watchdog
# came from those. Most resets since then came from the PMIC (power loss,
# RESETB), not from a hang; bluerelief-bootcause records which.
if sync_file etc/tmpfiles.d/rk3399-clocks.conf \
    /etc/tmpfiles.d/rk3399-clocks.conf 0644; then
  sudo systemd-tmpfiles --create /etc/tmpfiles.d/rk3399-clocks.conf
fi
if sync_file etc/systemd/system.conf.d/10-watchdog.conf \
    /etc/systemd/system.conf.d/10-watchdog.conf 0644; then
  sudo systemctl daemon-reexec
fi
if sync_file etc/systemd/journald.conf.d/10-sync.conf \
    /etc/systemd/journald.conf.d/10-sync.conf 0644; then
  sudo systemctl restart systemd-journald
fi
if sync_file etc/NetworkManager/conf.d/20-wifi-powersave.conf \
    /etc/NetworkManager/conf.d/20-wifi-powersave.conf 0644; then
  sudo nmcli connection reload
fi
# Without this, nmtui over ssh can never rescan: a remote session has no seat,
# so NM's polkit actions fall through to auth_admin with no agent to answer.
if sync_file etc/polkit-1/rules.d/49-nm-sudo.rules \
    /etc/polkit-1/rules.d/49-nm-sudo.rules 0644; then
  sudo systemctl try-restart polkit
fi
# wifi-regdomain.service runs iw; without the package the board silently stays
# on regdomain 00.
if [ ! -x /usr/sbin/iw ]; then
  echo "  installing iw (wifi-regdomain.service needs it)"
  sudo apt-get install -y -q iw
fi
sudo systemctl start wifi-regdomain.service

# Every switch is enforced by ExecCondition= at boot; this reconciles what is
# running right now to whatever the config says.
echo "Applying feature switches..."
sudo bluerelief-config apply

# A feature that is switched off must not be restarted back into life just
# because its binary changed.
switch_on() {
  val=$(sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" \
    /etc/BlueRelief/bluerelief.conf 2>/dev/null | tail -1 | tr -d "[:space:]")
  case "$val" in
    off|OFF|Off|0|false|no) return 1 ;;
    *) return 0 ;;
  esac
}

if [ "$restart_raspotify" = 1 ] && switch_on SPOTIFY; then
  echo "Restarting raspotify"
  sudo systemctl restart raspotify
fi
if [ "$restart_shairport" = 1 ] && switch_on AIRPLAY; then
  echo "Restarting shairport-sync"
  sudo systemctl restart shairport-sync
fi

if [ "$restart_server" = 1 ]; then
  echo "Restarting bluerelief-server"
  sudo systemctl restart bluerelief-server
fi
if [ "$restart_airplay_bridge" = 1 ] && switch_on AIRPLAY; then
  echo "Restarting bluerelief-airplay-bridge"
  sudo systemctl restart bluerelief-airplay-bridge
fi
if [ "$restart_watchdog" = 1 ] && switch_on WATCHDOG; then
  echo "Restarting bluerelief-watchdog.timer"
  sudo systemctl restart bluerelief-watchdog.timer
fi

echo "Service status:"
for svc in bluerelief-server raspotify shairport-sync bluerelief-airplay-bridge bluerelief-watchdog.timer; do
  case "$svc" in
    raspotify)                                key=SPOTIFY ;;
    shairport-sync|bluerelief-airplay-bridge) key=AIRPLAY ;;
    bluerelief-watchdog.timer)                key=WATCHDOG ;;
    *)                                        key= ;;
  esac
  if [ -n "$key" ] && ! switch_on "$key"; then
    printf "  %-24s off (%s=off)\n" "$svc" "$key"
    continue
  fi
  state=$(systemctl is-active "$svc" 2>/dev/null || true)
  printf "  %-24s %s\n" "$svc" "$state"
done
REMOTE
