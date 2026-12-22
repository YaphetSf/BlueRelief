"""What airplay-event writes."""

import base64
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

BIN = Path(__file__).resolve().parent.parent / "bin"


def item(kind: str, code: str, data: bytes = b"") -> str:
    encoded = f'<data encoding="base64">{base64.b64encode(data).decode()}</data>' if data else ""
    return f"<item><type>{kind.encode().hex()}</type><code>{code.encode().hex()}</code><length>{len(data)}</length>{encoded}</item>\n"


class AirPlayTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)

    def airplay(self, *items: str) -> dict:
        subprocess.run([BIN / "airplay-event", "--metadata-pipe", "-", "--artwork-file", self.folder / "artwork"],
                       check=True, env={"PATH": os.environ["PATH"], "BLUERELIEF_STATE_DIR": str(self.folder)},
                       input="".join(items), text=True)
        return json.loads((self.folder / "airplay.json").read_text(encoding="utf-8"))

    def test_it_plays_pauses_and_leaves(self):
        state = self.airplay(item("ssnc", "pbeg"), item("core", "minm", b"Cast"), item("core", "asar", b"Host"),
                             item("ssnc", "PICT", b"\xff\xd8 art"), item("ssnc", "pvol", b"-15.00,0,0,0"))
        self.assertEqual((state["source"], state["playback"]["is_playing"]), ({"kind": "airplay", "active": True}, True))
        self.assertEqual((state["track"]["name"], state["track"]["artists"]), ("Cast", ["Host"]))
        self.assertRegex(state["track"]["covers"][0], r"^/v1/artwork\?rev=[0-9a-f]{12}$")
        self.assertEqual((self.folder / "artwork").read_bytes(), b"\xff\xd8 art")
        self.assertEqual(state["settings"]["volume_percent"], 50)
        state = self.airplay(item("ssnc", "pfls"))
        self.assertEqual((state["source"]["active"], state["playback"]["is_playing"]), (True, False))
        self.assertFalse(self.airplay(item("ssnc", "pend"))["source"]["active"])
        self.assertIsNone(self.airplay(item("ssnc", "disc"))["track"])


if __name__ == "__main__":
    unittest.main()
