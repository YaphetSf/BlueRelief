package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func load(t *testing.T, text string) State {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestPositionRunsOnlyWhilePlaying(t *testing.T) {
	text := `{"playback": {"is_playing": %, "position_ms": 10000,
		"position_updated_at": "2026-05-14T15:22:15.144Z"}, "track": {"duration_ms": 60000}}`
	at := time.Date(2026, 5, 14, 15, 22, 20, 144e6, time.UTC)
	for playing, want := range map[string]int{"true": 15000, "false": 10000} {
		state := load(t, replace(text, playing))
		if got := state.PositionMS(at); got != want {
			t.Errorf("playing %s: %d, want %d", playing, got, want)
		}
		if got := state.PositionMS(at.Add(-time.Hour)); got != 10000 {
			t.Errorf("playing %s before the clock was set: %d", playing, got)
		}
	}
	if got := load(t, replace(text, "true")).PositionMS(at.Add(time.Hour)); got != 60000 {
		t.Errorf("past the end: %d", got)
	}
}

func replace(text, value string) string {
	for i := range text {
		if text[i] == '%' {
			return text[:i] + value + text[i+1:]
		}
	}
	return text
}

func TestPlayingNamesTheActiveSource(t *testing.T) {
	for text, want := range map[string]string{
		`{}`: "",
		`{"source": {"kind": "idle", "active": false}}`:    "",
		`{"source": {"kind": "airplay", "active": false}}`: "",
		`{"source": {"kind": "airplay", "active": true}}`:  AirPlay,
		`{"source": {"kind": "spotify", "active": true}}`:  Spotify,
	} {
		if got := load(t, text).Playing(); got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
}

func TestNullsAndMissingFileLoad(t *testing.T) {
	state := load(t, `{"playback": {"position_ms": null, "position_updated_at": null}, "track": null,
		"settings": {"repeat": null, "shuffle": null, "volume_percent": null}, "session": {"user_name": null}}`)
	if state.PositionMS(time.Now()) != 0 || state.Track != nil || state.Settings.Repeat != nil {
		t.Fatalf("state = %+v", state)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); !os.IsNotExist(err) {
		t.Fatalf("err = %v", err)
	}
}
