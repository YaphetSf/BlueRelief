// Package state is what one source does on the speaker: AirPlay, or a person's Spotify.
package state

import "time"

const (
	Spotify = "spotify"
	AirPlay = "airplay"
)

type State struct {
	Source   Source
	Playback Playback
	Track    *Track
	Settings Settings
}

type Source struct {
	// Kind is empty while the source does not answer.
	Kind   string
	Active bool
	// SignedIn is whether a Spotify has its account.
	SignedIn bool
	// Sender is the name of the phone an AirPlay comes from.
	Sender string
}

type Playback struct {
	IsPlaying bool
	// Sounds is whether it can be heard. A song that is only loading plays already.
	Sounds            bool
	PositionMS        int
	PositionUpdatedAt time.Time
	// Speed is what the position runs at while it plays: 1, a podcast's own, or 0 for a song that loads.
	Speed float64
}

type Track struct {
	ID         string
	Name       string
	DurationMS int
	// Cover is a public URL, or AirPlay's file on the board.
	Cover    string
	Album    string
	Artists  []string
	ShowName string
}

type Settings struct {
	// VolumePercent is nil until the source has told it.
	VolumePercent *int
	Shuffle       bool
	Repeat        string
}

// PositionMS is where the track stands at now, never past its end.
func (s State) PositionMS(now time.Time) int {
	position := s.Playback.PositionMS
	if s.Playback.IsPlaying && !s.Playback.PositionUpdatedAt.IsZero() {
		passed := max(now.Sub(s.Playback.PositionUpdatedAt), 0)
		position += int(float64(passed.Milliseconds()) * s.Playback.Speed)
	}
	if s.Track != nil && s.Track.DurationMS > 0 {
		position = min(position, s.Track.DurationMS)
	}
	return max(position, 0)
}
