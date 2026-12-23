package state

import (
	"testing"
	"time"
)

func TestPositionRunsOnlyWhilePlaying(t *testing.T) {
	synced := time.Date(2026, 5, 14, 15, 22, 15, 144e6, time.UTC)
	at := synced.Add(10 * time.Second)
	song := func(playing bool, speed float64) State {
		return State{
			Playback: Playback{IsPlaying: playing, PositionMS: 1000, PositionUpdatedAt: synced, Speed: speed},
			Track:    &Track{DurationMS: 60000},
		}
	}
	for _, test := range []struct {
		name    string
		playing bool
		speed   float64
		want    int
	}{
		{"playing", true, 1, 11000},
		{"a podcast at one and a half", true, 1.5, 16000},
		{"loading", true, 0, 1000},
		{"paused", false, 1, 1000},
	} {
		if got := song(test.playing, test.speed).PositionMS(at); got != test.want {
			t.Errorf("%s: %d, want %d", test.name, got, test.want)
		}
		if got := song(test.playing, test.speed).PositionMS(at.Add(-time.Hour)); got != 1000 {
			t.Errorf("%s before the clock was set: %d", test.name, got)
		}
	}
	if got := song(true, 1).PositionMS(at.Add(time.Hour)); got != 60000 {
		t.Errorf("past the end: %d", got)
	}
	if got := (State{Playback: Playback{IsPlaying: true, Speed: 1}}).PositionMS(at); got != 0 {
		t.Errorf("a source that does not tell its position: %d", got)
	}
}
