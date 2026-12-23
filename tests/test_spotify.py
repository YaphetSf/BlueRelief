"""Whose Spotify bluerelief-spotify keeps signed in, with a Soloist that only signs in, and when it gets a new build."""

import os
import subprocess
import tarfile
import tempfile
import unittest
from pathlib import Path

BIN = Path(__file__).resolve().parent.parent / "bin"

# bwrap <options> --bind <home>/data /data <options> soloist <options>
SOLOIST = """#!/bin/sh
while [ "$2" != /data ]; do shift; done
echo $$ >"$1/soloist.pid"
echo "$1" >>"$RAN"
echo "2026-12-22 23:10:06.946: logged in as $ACCOUNT"
[ -z "$STAYS" ] || exit 0
exec sleep 20
"""

# One that answers `ctl now --json`, with what is in <home>/now.
NOW = """#!/bin/sh
for word; do case $word in */people/*/data) home=${word%/data} ;; esac; done
case "$*" in *"ctl now --json"*) cat "$home/now" ;; esac
"""
CURL = """#!/bin/sh
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2 ;; --time-cond) held=$2 ;; esac
  shift
done
[ ! "$BUILD" -nt "$held" ] || cp -p "$BUILD" "$out"
"""
SUDO = """#!/bin/sh
echo "$*" >>"$ASKED"
"""
RESTART = "systemctl try-restart bluerelief-spotify@*.service"
UPGRADE = "dist-upgrade"


class SignInTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.people = self.folder / "people"
        (self.people / "sienna").mkdir(parents=True)
        (self.people / "sienna" / "account").write_text("hers\n")
        fake = self.folder / "path" / "bwrap"
        fake.parent.mkdir()
        fake.write_text(SOLOIST)
        fake.chmod(0o755)

    def spotify(self, *arguments: str, **environment: str) -> subprocess.CompletedProcess:
        return subprocess.run([BIN / "bluerelief-spotify", *arguments], capture_output=True, text=True, timeout=15,
                              env={"PATH": f"{self.folder / 'path'}:{os.environ['PATH']}", "RAN": str(self.folder / "ran"),
                                   "BLUERELIEF_SOLOIST": str(self.folder), **environment})

    def test_an_account_keeps_the_one_it_picks(self):
        said = self.spotify("run", "ding", ACCOUNT="his", STAYS="yes").stdout
        self.assertEqual(said, "2026-12-22 23:10:06.946: logged in as his\n")
        self.assertEqual((self.people / "ding" / "account").read_text(), "his\n")

    def test_an_account_that_has_one_is_signed_out_of_a_second(self):
        said = self.spotify("run", "ding", ACCOUNT="hers", STAYS="").stdout
        self.assertIn("that account has BlueRelief as sienna already", said)
        self.assertEqual([person.name for person in self.people.iterdir()], ["sienna"])

    def test_it_comes_back_as_the_same_person(self):
        self.spotify("run", "sienna", ACCOUNT="hers", STAYS="yes")
        self.assertEqual((self.people / "sienna" / "account").read_text(), "hers\n")

    def test_nobody_is_made_up(self):
        refused = self.spotify("--help")
        self.assertEqual((refused.returncode, refused.stderr), (1, "bluerelief-spotify: no --help here, only sienna\n"))
        self.assertEqual([person.name for person in self.people.iterdir()], ["sienna"])
        self.assertFalse((self.folder / "ran").exists())


class UpdateTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        for name, fake in {"bwrap": NOW, "curl": CURL, "sudo": SUDO}.items():
            program = self.folder / "path" / name
            program.parent.mkdir(exist_ok=True)
            program.write_text(fake)
            program.chmod(0o755)
        (self.folder / "soloist").write_text("new")
        with tarfile.open(self.folder / "build.tar.gz", "w:gz") as build:
            build.add(self.folder / "soloist", "soloist")
        (self.folder / "bin").mkdir()
        (self.folder / "bin" / "soloist").write_text("old")
        os.utime(self.folder / "bin", (0, 0))

    def update(self, **playing: str) -> str:
        for person, now in playing.items():
            (self.folder / "people" / person).mkdir(parents=True)
            (self.folder / "people" / person / "now").write_text(now)
        return subprocess.run([BIN / "bluerelief-spotify", "update"], capture_output=True, text=True, timeout=15, check=True,
                              env={"PATH": f"{self.folder / 'path'}:{os.environ['PATH']}", "TMPDIR": str(self.folder),
                                   "BLUERELIEF_SOLOIST": str(self.folder), "BUILD": str(self.folder / "build.tar.gz"),
                                   "ASKED": str(self.folder / "asked")}).stdout

    def test_a_new_build_goes_in_and_everyone_runs_it(self):
        # What someone plays on their phone is no reason to wait, nor is one who is signed out.
        self.update(ding='{"type": "playback_state", "status": "playing",\n "is_active": false}', sienna="")
        self.assertEqual((self.folder / "bin" / "soloist").read_text(), "new")
        self.assertIn(RESTART, (self.folder / "asked").read_text())

    def test_it_goes_in_once(self):
        self.update()
        (self.folder / "asked").unlink()
        self.assertEqual(self.update(), "nothing new\n")
        asked = (self.folder / "asked").read_text()
        self.assertNotIn(RESTART, asked)
        self.assertIn(UPGRADE, asked)

    def test_it_waits_for_a_song_on_the_speaker(self):
        said = self.update(ding="", sienna='{"is_active": true, "status": "playing"}')
        self.assertEqual(said, "a song is playing; not installed this time\n")
        self.assertEqual((self.folder / "bin" / "soloist").read_text(), "old")
        # Debian's fixes do not.
        self.assertIn(UPGRADE, (self.folder / "asked").read_text())


if __name__ == "__main__":
    unittest.main()
