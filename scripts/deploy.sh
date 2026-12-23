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
  sudo apt-get install -y -q iw </dev/null
fi

# again <unit>: something it reads has changed, so it is started again below, if it runs.
restart=
again() {
  case "$restart " in
    *" $1 "*) ;;
    *) restart="$restart $1" ;;
  esac
}

echo "Syncing programs..."
if sync_file bluerelief-server /usr/local/bin/bluerelief-server 0755; then
  again bluerelief-server.service
fi
for f in bin/*; do
  name=$(basename "$f")
  if sync_file "$f" "/usr/local/bin/$name" 0755; then
    case "$name" in
      bluerelief-spotify) again 'bluerelief-spotify@*.service' ;;
      airplay-event) again bluerelief-airplay-bridge.service ;;
    esac
  fi
done

echo "Syncing systemd units..."
for unit in etc/systemd/system/*.service etc/systemd/system/*.timer; do
  name=$(basename "$unit")
  if sync_file "$unit" "/etc/systemd/system/$name" 0644; then
    case "$name" in
      bluerelief-spotify@.service) again 'bluerelief-spotify@*.service' ;;
      bluerelief-server.service | bluerelief-airplay-bridge.service) again "$name" ;;
    esac
  fi
done
# shairport-sync.service belongs to apt, so its feature switch lives in a
# drop-in rather than in a unit file we own.
dropin=etc/systemd/system/shairport-sync.service.d/bluerelief.conf
if sync_file "$dropin" "/$dropin" 0644; then
  again shairport-sync.service
fi

echo "Syncing runtime config..."
sync_file etc/tmpfiles.d/bluerelief.conf /etc/tmpfiles.d/bluerelief.conf 0644 || true
sudo systemd-tmpfiles --create /etc/tmpfiles.d/bluerelief.conf
if sudo test -f /etc/shairport-sync.conf; then
  shairport_tmp=$(mktemp)
  sudo cp /etc/shairport-sync.conf "$shairport_tmp"
  sed -i -E 's|^[[:space:]]*name[[:space:]]*=.*|  name = "BlueRelief AirPlay";|' "$shairport_tmp"
  sed -i -E 's|^[[:space:]]*pipe_name[[:space:]]*=.*|  pipe_name = "/run/BlueRelief/airplay-metadata";|' "$shairport_tmp"
  sed -i -E 's|^[[:space:]]*output_device[[:space:]]*=.*|  output_device = "pipewire";|' "$shairport_tmp"
  if sync_file "$shairport_tmp" /etc/shairport-sync.conf 0644; then
    again shairport-sync.service
  fi
  rm -f "$shairport_tmp"
fi
if sync_file etc/dbus-1/system.d/bluerelief-airplay.conf \
    /etc/dbus-1/system.d/bluerelief-airplay.conf 0644; then
  sudo systemctl reload dbus
  again shairport-sync.service
fi
# /etc/BlueRelief/bluerelief.conf is the board's feature state: created once,
# never overwritten.
if [ ! -f /etc/BlueRelief/bluerelief.conf ]; then
  sudo install -D -m 0644 etc/BlueRelief/bluerelief.conf.example /etc/BlueRelief/bluerelief.conf
  echo "  → /etc/BlueRelief/bluerelief.conf (new; set SPOTIFY_CLIENT_ID)"
fi

sudo systemctl daemon-reload
sudo systemctl -q enable \
  bluerelief-server.service \
  bluerelief-airplay-bridge.service \
  bluerelief-spotify-update.timer \
  bluerelief-bootcause.service \
  wifi-regdomain.service
if [ -n "$restart" ]; then
  echo "Restarting what runs of:$restart"
  # shellcheck disable=SC2086
  sudo systemctl try-restart $restart
fi
# bluerelief-bootcause is a oneshot that stays active, so this records the
# current boot on the first deploy and is a no-op on every later one.
sudo systemctl start \
  bluerelief-server.service \
  bluerelief-spotify-update.timer \
  bluerelief-bootcause.service \
  wifi-regdomain.service

# Every switch is enforced by ExecCondition= at boot; this reconciles what is
# running right now to whatever the config says.
echo "Applying feature switches..."
sudo bluerelief-config apply

systemctl list-units --all --no-legend --no-pager 'bluerelief-*' shairport-sync.service
REMOTE
