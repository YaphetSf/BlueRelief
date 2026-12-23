"""What bluerelief-config has systemd do, with a systemctl that only writes it down."""

import os
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

CONFIG = Path(__file__).resolve().parent.parent / "bin" / "bluerelief-config"

SYSTEMCTL = """#!/bin/sh
case $1 in
  list-units) for unit in $LOADED; do echo "$unit loaded active running A Spotify"; done ;;
  *) echo "$*" >>"$ASKED" ;;
esac
"""


def spotify(*people: str) -> str:
    return " ".join(f"bluerelief-spotify@{person}.service" for person in people)


class ConfigTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.file = self.folder / "bluerelief.conf"
        self.file.write_text("SPOTIFY=on\nAIRPLAY=on\nSPOTIFY_PEOPLE=ding sienna\n")
        self.asked = self.folder / "asked"
        started = self.folder / "started"
        started.mkdir()
        # The server has read it.
        for path, ago in {self.file: 20, started: 10}.items():
            os.utime(path, (time.time() - ago,) * 2)
        fake = self.folder / "path" / "systemctl"
        fake.parent.mkdir()
        fake.write_text(SYSTEMCTL)
        fake.chmod(0o755)

    def config(self, *arguments: str, loaded: str = "") -> int:
        self.asked.write_text("")
        return subprocess.run([CONFIG, *arguments], capture_output=True, timeout=15,
                              env={"PATH": f"{self.folder / 'path'}:{os.environ['PATH']}", "LOADED": loaded,
                                   "ASKED": str(self.asked), "BLUERELIEF_CONF": str(self.file),
                                   "BLUERELIEF_STARTED": str(self.folder / "started")}).returncode

    def test_people_come_and_go(self):
        self.config("SPOTIFY_PEOPLE", "ding guest", loaded=spotify("ding", "sienna"))
        self.assertEqual(self.asked.read_text().splitlines(), [
            f"disable --now {spotify('sienna')}",
            f"enable {spotify('ding', 'guest')}",
            f"start {spotify('ding', 'guest')}",
            "start shairport-sync.service bluerelief-airplay-bridge.service",
            "try-restart bluerelief-server.service",
        ])

    def test_nobody_is_left(self):
        self.file.write_text("SPOTIFY_PEOPLE=\n")
        self.config("apply", loaded=spotify("ding"))
        self.assertEqual(self.asked.read_text().splitlines()[:2],
                         [f"disable --now {spotify('ding')}", "start shairport-sync.service bluerelief-airplay-bridge.service"])

    def test_a_switch_leaves_people_enabled(self):
        self.config("SPOTIFY", "off", loaded=spotify("ding", "sienna"))
        asked = self.asked.read_text().splitlines()
        self.assertEqual(asked[:2], [f"enable {spotify('ding', 'sienna')}", f"stop {spotify('ding', 'sienna')}"])

    def test_the_server_starts_again_only_for_what_it_has_not_read(self):
        self.config("apply")
        self.assertNotIn("bluerelief-server", self.asked.read_text())
        self.file.touch()
        self.config("apply")
        self.assertIn("try-restart bluerelief-server.service", self.asked.read_text())

    def test_a_new_name_starts_the_speakers_that_run_again_and_then_the_others(self):
        self.config("SPOTIFY_DEVICE_NAME", "Kitchen")
        asked = self.asked.read_text().splitlines()
        self.assertEqual(asked[0], "try-restart bluerelief-spotify@*.service")
        self.assertIn(f"start {spotify('ding', 'sienna')}", asked)

    def test_who_may_start(self):
        for switch, answers in {"on": {"ding": 0, "sienna": 0, "guest": 1, "": 0}, "off": {"ding": 1, "guest": 1, "": 1}}.items():
            self.file.write_text(f"SPOTIFY={switch}\nSPOTIFY_PEOPLE=ding  sienna\n")
            for person, answer in answers.items():
                self.assertEqual(self.config("check", "SPOTIFY", person), answer, (switch, person))
        self.file.unlink()
        self.assertEqual(self.config("check", "SPOTIFY", "guest"), 0)


if __name__ == "__main__":
    unittest.main()
