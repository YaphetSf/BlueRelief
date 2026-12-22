// Package state reads /run/BlueRelief/state.json, which spotify-event and
// airplay-event write under one lock.
package state

import (
	"encoding/json"
	"os"
	"time"
)

const (
	Spotify = "spotify"
	AirPlay = "airplay"
)

type State struct {
	Source   Source   `json:"source"`
	Session  Session  `json:"session"`
	Playback Playback `json:"playback"`
	Track    *Track   `json:"track"`
	Settings Settings `json:"settings"`
}

type Source struct {
	Kind   string `json:"kind"`
	Active bool   `json:"active"`
}

// Session is Spotify's: which account has the speaker, whatever plays on it.
type Session struct {
	Connected bool   `json:"connected"`
	UserName  string `json:"user_name"`
}

type Playback struct {
	IsPlaying         bool      `json:"is_playing"`
	PositionMS        *int      `json:"position_ms"`
	PositionUpdatedAt time.Time `json:"position_updated_at"`
}

type Track struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	DurationMS *int     `json:"duration_ms"`
	Covers     []string `json:"covers"`
	Album      string   `json:"album"`
	Artists    []string `json:"artists"`
	ShowName   string   `json:"show_name"`
}

type Settings struct {
	VolumePercent *int    `json:"volume_percent"`
	Shuffle       *bool   `json:"shuffle"`
	Repeat        *string `json:"repeat"`
}

func Load(path string) (State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, err
	}
	return state, nil
}

// Playing names the source that has the speaker, or "" when none does.
func (s State) Playing() string {
	if s.Source.Active && (s.Source.Kind == Spotify || s.Source.Kind == AirPlay) {
		return s.Source.Kind
	}
	return ""
}

// PositionMS is where the track stands at now, never past its end.
func (s State) PositionMS(now time.Time) int {
	if s.Playback.PositionMS == nil {
		return 0
	}
	position := *s.Playback.PositionMS
	if s.Playback.IsPlaying && !s.Playback.PositionUpdatedAt.IsZero() {
		position += int(max(now.Sub(s.Playback.PositionUpdatedAt), 0) / time.Millisecond)
	}
	if s.Track != nil && s.Track.DurationMS != nil {
		position = min(position, *s.Track.DurationMS)
	}
	return max(position, 0)
}
