"""Whose Spotify bluerelief-spotify keeps signed in, with a Soloist that only signs in."""

import os
import subprocess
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


if __name__ == "__main__":
    unittest.main()
