"""What the two event scripts write: one state file, one source at a time."""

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


class EventTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.environment = {"PATH": os.environ["PATH"], "BLUERELIEF_STATE_DIR": str(self.folder)}

    def state(self) -> dict:
        return json.loads((self.folder / "state.json").read_text(encoding="utf-8"))

    def spotify(self, event: str, **fields: str) -> dict:
        subprocess.run([BIN / "spotify-event"], check=True, env=self.environment | {"PLAYER_EVENT": event} | fields)
        return self.state()

    def airplay(self, *items: str) -> dict:
        subprocess.run([BIN / "airplay-event", "--metadata-pipe", "-", "--artwork-file", self.folder / "artwork"],
                       check=True, env=self.environment, input="".join(items), text=True)
        return self.state()

    def play_spotify(self) -> dict:
        self.spotify("session_connected", USER_NAME="listener", CONNECTION_ID="1")
        self.spotify("track_changed", TRACK_ID="t1", NAME="Song", ARTISTS="A\nB", DURATION_MS="60000", COVERS="https://art")
        return self.spotify("playing", TRACK_ID="t1", POSITION_MS="1000")

    def test_spotify_plays_and_leaves(self):
        state = self.play_spotify()
        self.assertEqual((state["source"]["kind"], state["source"]["active"]), ("spotify", True))
        self.assertEqual((state["track"]["name"], state["track"]["artists"]), ("Song", ["A", "B"]))
        self.assertEqual((state["playback"]["is_playing"], state["playback"]["position_ms"]), (True, 1000))
        state = self.spotify("session_disconnected", USER_NAME="listener")
        self.assertFalse(state["source"]["active"])
        self.assertIsNone(state["track"])
        self.assertEqual((state["session"]["connected"], state["session"]["user_name"]), (False, "listener"))

    def test_repeat_names_what_repeats(self):
        for context, track, mode in (("false", "false", "off"), ("true", "false", "context"), ("false", "true", "track")):
            self.assertEqual(self.spotify("repeat_changed", REPEAT=context, REPEAT_TRACK=track)["settings"]["repeat"], mode)

    def test_airplay_takes_the_speaker_and_leaves_the_session(self):
        self.play_spotify()
        state = self.airplay(item("ssnc", "pbeg"), item("ssnc", "snam", b"Phone"), item("core", "minm", b"Cast"),
                             item("ssnc", "PICT", b"\xff\xd8 art"))
        self.assertEqual((state["source"]["kind"], state["track"]["name"]), ("airplay", "Cast"))
        self.assertRegex(state["track"]["covers"][0], r"^/v1/artwork\?rev=[0-9a-f]{12}$")
        self.assertEqual((state["session"]["connected"], state["session"]["user_name"]), (True, "listener"))
        # Spotify's pause, which the server asks for next, is not AirPlay's.
        self.assertTrue(self.spotify("paused", POSITION_MS="5000")["playback"]["is_playing"])
        # Another account may take Spotify's session meanwhile, or leave it.
        self.assertFalse(self.spotify("session_disconnected", USER_NAME="listener")["session"]["connected"])
        self.assertEqual(self.state()["source"]["kind"], "airplay")

    def test_spotify_takes_the_speaker_back(self):
        self.airplay(item("ssnc", "pbeg"), item("core", "minm", b"Cast"))
        state = self.spotify("playing", TRACK_ID="t1", POSITION_MS="0")
        self.assertEqual(state["source"]["kind"], "spotify")
        self.assertIsNone(state["track"])
        self.assertEqual(self.airplay(item("ssnc", "pfls"), item("ssnc", "pend"))["source"]["kind"], "spotify")


if __name__ == "__main__":
    unittest.main()
