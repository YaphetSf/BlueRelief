#!/bin/sh
set -eu

# AirPlay 2: shairport-sync, and nqptp, the clock it keeps time by. Debian 12 has
# the first from 2021 and not the second. deploy.sh runs this on the board, as
# ding. It builds them when they are not there in these versions, and touches the
# ones that play only when both are built. Their settings and units are in etc/.

shairport=5.9
shairport_sha256=4f64fa88742f980be8fb376938f8a5d5eab535bfb042da3184074d5ec7d0909e
nqptp=1.2.9
nqptp_sha256=6aa1d73b8ee760bf19378c319db0d0537a867ff961764b150e19f87d96a02210

version() { "/usr/local/bin/$1" -V 2>/dev/null || true; }

# fetch <program> <version> <checksum>
fetch() {
  curl -fsSL --retry 3 -o "$1.tar.gz" "https://github.com/mikebrady/$1/archive/refs/tags/$2.tar.gz"
  echo "$3  $1.tar.gz" | sha256sum -c --quiet
  mkdir "$1"
  tar -xzf "$1.tar.gz" -C "$1" --strip-components=1
}

# build <program> <options of its configure>
# On two cores and behind everything else: the alarm's Zigbee runs on this board.
build() {
  (cd "$1" && shift && nice autoreconf -fi && nice ./configure "$@" && nice make -j2) >"$1.log" 2>&1 || {
    tail -30 "$1.log" >&2
    exit 1
  }
}

case "$(version nqptp) $(version shairport-sync)" in
  "Version: $nqptp."*" $shairport-AirPlay2-"*) exit ;;
esac
echo "Building nqptp $nqptp and shairport-sync $shairport..."
sudo apt-get -qq update
sudo DEBIAN_FRONTEND=noninteractive apt-get -qqy install --no-install-recommends \
  build-essential autoconf automake libtool pkg-config xxd curl \
  libpopt-dev libconfig-dev libasound2-dev libavahi-client-dev libssl-dev libsoxr-dev libplist-dev libplist-utils \
  libsodium-dev uuid-dev libgcrypt20-dev libglib2.0-dev libavutil-dev libavcodec-dev libavformat-dev libswresample-dev \
  avahi-daemon pipewire-alsa >/dev/null
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
fetch nqptp "$nqptp" "$nqptp_sha256"
fetch shairport-sync "$shairport" "$shairport_sha256"
build nqptp
# MPRIS is how bluerelief-server follows it; D-Bus tells the phone's name.
build shairport-sync --sysconfdir=/etc --without-configfiles --with-airplay-2 --with-ssl=openssl \
  --with-avahi --with-alsa --with-soxr --with-mpris-interface --with-dbus-interface
sudo make -s -C nqptp install >/dev/null
sudo make -s -C shairport-sync install >/dev/null
# shairport-sync goes along with it.
if systemctl -q is-active nqptp.service; then
  sudo systemctl restart nqptp.service
fi
