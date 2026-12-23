#!/bin/sh
set -eu

# Once, on a freshly flashed board, as ding, after the first deploy: the Debian 13
# folder Soloist runs in, and its newest build. Then `bluerelief-spotify key` and
# `bluerelief-config SPOTIFY_PEOPLE "<device key names>"`.

base=/var/lib/soloist

sudo apt-get install -y -q debootstrap bubblewrap pipewire pipewire-alsa pipewire-pulse wireplumber
sudo loginctl enable-linger "$(id -un)"
# Newly installed, PipeWire would wait for the next boot.
export XDG_RUNTIME_DIR="/run/user/$(id -u)"
systemctl --user daemon-reload
systemctl --user start pipewire.service pipewire-pulse.service wireplumber.service
sudo install -d -o "$(id -un)" -g "$(id -gn)" -m 0700 "$base" "$base/credentials" "$base/people"
if [ ! -d "$base/root" ]; then
  sudo debootstrap --variant=minbase --include=ca-certificates,libpipewire-0.3-0t64,libpipewire-0.3-modules,libpulse0 \
    trixie "$base/root" http://deb.debian.org/debian
  echo "deb http://deb.debian.org/debian-security trixie-security main" | sudo tee -a "$base/root/etc/apt/sources.list" >/dev/null
  # What bluerelief-spotify binds something to.
  sudo install -d "$base/root/opt/soloist" "$base/root/data" "$base/root/cache"
  sudo touch "$base/root/etc/machine-id"
fi
if [ ! -f "$base/device_id" ]; then
  tr -d '\n' </proc/sys/kernel/random/uuid >"$base/device_id"
fi
"$(dirname -- "$0")/../bin/bluerelief-spotify" update

# Soloist and AirPlay each have a volume of their own, so the card's stays full.
wpctl set-volume @DEFAULT_AUDIO_SINK@ 1.0
