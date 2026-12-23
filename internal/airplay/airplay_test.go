package airplay

import (
	"reflect"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"bluerelief/internal/state"
)

// told is what shairport-sync 5.9 answers to GetAll, without what nobody reads.
func told(status string, position time.Duration, song map[string]any) map[string]dbus.Variant {
	metadata := map[string]dbus.Variant{}
	for name, value := range song {
		metadata[name] = dbus.MakeVariant(value)
	}
	return map[string]dbus.Variant{
		"CanPlay":        dbus.MakeVariant(status != "Stopped"),
		"PlaybackStatus": dbus.MakeVariant(status),
		"Position":       dbus.MakeVariant(position.Microseconds()),
		"Volume":         dbus.MakeVariant(0.426667),
		"Rate":           dbus.MakeVariant(1.0),
		"Metadata":       dbus.MakeVariant(metadata),
	}
}

func TestStateOf(t *testing.T) {
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	volume := 43
	session := state.State{
		Source:   state.Source{Kind: state.AirPlay, Active: true},
		Playback: state.Playback{IsPlaying: true, Sounds: true, PositionMS: 61500, PositionUpdatedAt: at, Speed: 1},
		Track: &state.Track{ID: "airplay:9018", Name: "Song", Album: "Album", Artists: []string{"A, B"}, DurationMS: 200040,
			Cover: "/run/shairport-sync/cover-1.jpg"},
		Settings: state.Settings{VolumePercent: &volume},
	}
	song := map[string]any{
		"mpris:trackid": dbus.ObjectPath("/org/gnome/ShairportSync/9018"), "mpris:length": int64(200040000),
		"mpris:artUrl": "file:///run/shairport-sync/cover-1.jpg",
		"xesam:title":  "Song", "xesam:album": "Album", "xesam:artist": []string{"A, B"},
	}
	paused := session
	paused.Playback.IsPlaying, paused.Playback.Sounds = false, false
	// What the song before had is gone.
	bare := session
	bare.Track = &state.Track{ID: "airplay:Memo", Name: "Memo"}
	unnamed := session
	unnamed.Track = &state.Track{ID: "airplay:"}

	for name, test := range map[string]struct {
		told map[string]dbus.Variant
		want state.State
	}{
		"playing":                         {told("Playing", 61500*time.Millisecond, song), session},
		"paused":                          {told("Paused", 61500*time.Millisecond, song), paused},
		"ended":                           {told("Stopped", 61500*time.Millisecond, song), state.State{Source: state.Source{Kind: state.AirPlay}}},
		"only a title":                    {told("Playing", 61500*time.Millisecond, map[string]any{"xesam:title": "Memo"}), bare},
		"a cover that could not be saved": {told("Playing", 61500*time.Millisecond, map[string]any{"mpris:artUrl": "file://(null)"}), unnamed},
		"nothing told":                    {nil, state.State{Source: state.Source{Kind: state.AirPlay}}},
	} {
		if got := stateOf(test.told, at); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: %+v, track %+v", name, got, got.Track)
		}
	}
}

func TestAPositionThatStandsStillIsAPause(t *testing.T) {
	began := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	const paused = -1
	for name, looks := range map[string][]struct {
		after, position time.Duration
		// speed is what comes of it.
		speed float64
	}{
		"a phone that pauses and goes on": {
			{0, 10 * time.Second, 1},
			{2 * time.Second, 12 * time.Second, 1},
			{4 * time.Second, 13 * time.Second, 1},
			{4100 * time.Millisecond, 13 * time.Second, 1},
			{6 * time.Second, 13 * time.Second, paused},
			{8 * time.Second, 13 * time.Second, paused},
			{10 * time.Second, 14 * time.Second, 1},
		},
		"the next song": {
			{0, 200 * time.Second, 1},
			{2 * time.Second, 202 * time.Second, 1},
			{4 * time.Second, 0, 1},
			{5 * time.Second, 0, 1},
			{6 * time.Second, time.Second, 1},
		},
		"a phone that tells no position": {
			{0, 0, 1},
			{2 * time.Second, 0, 0},
			{4 * time.Second, 0, 0},
		},
		"one that tells it once": {
			{0, 0, 1},
			{100 * time.Millisecond, 73 * time.Second, 1},
			{2 * time.Second, 73 * time.Second, 0},
		},
	} {
		var pace pace
		for _, look := range looks {
			at := began.Add(look.after)
			now := pace.judge(stateOf(told("Playing", look.position, nil), at), at)
			speed := now.Playback.Speed
			if !now.Playback.IsPlaying && !now.Playback.Sounds {
				speed = paused
			}
			if speed != look.speed {
				t.Errorf("%s: %v after %v, not %v", name, speed, look.after, look.speed)
			}
		}
		// A new session is judged anew.
		pace.judge(stateOf(told("Stopped", 0, nil), began), began)
		if pace.runs || !pace.since.IsZero() {
			t.Errorf("%s: it goes on after the end", name)
		}
	}
}
