// Package server is BlueRelief's HTTP API: what plays, the controls, each
// person's Spotify library and sign-in. Every request carries a device key.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"bluerelief/internal/accounts"
	"bluerelief/internal/devices"
	"bluerelief/internal/soloist"
	"bluerelief/internal/spotify"
	"bluerelief/internal/state"
)

const (
	service      = "music"
	pingInterval = 15 * time.Second
	bodyLimit    = 64 << 10
	artworkPath  = "/v1/artwork"
	commandLimit = 10 * time.Second
	// claimLimit is shorter than the 15 s that the app waits for an answer.
	claimLimit = 12 * time.Second
	// ownLevelAfter is how long someone is heard before the volume their Spotify tells is the speaker's.
	ownLevelAfter = 2 * time.Second
	// settling is how long a change waits for those that come with it: a song that starts is ten of them.
	settling = 50 * time.Millisecond
	// drift is how far the position on a phone may be off.
	drift = 500
)

var (
	// hideAfter is how long someone who signs in is still found on the network: their phone may not be done.
	hideAfter = 10 * time.Second
	// revealAgain is when a speaker that could not be shown, or hidden, is tried once more.
	revealAgain = 30 * time.Second
	// undoFor is how long someone else's music stays with whoever paused it, who may want it to go on after all.
	undoFor = 15 * time.Minute
)

// Source is what plays on the speaker: AirPlay, or a person's Spotify.
type Source interface {
	Play(ctx context.Context) error
	Pause(ctx context.Context) error
	Next(ctx context.Context) error
	Previous(ctx context.Context) error
	Volume(ctx context.Context, percent int) error
	// Follow reports every change until ctx ends.
	Follow(ctx context.Context, report func(state.State))
}

// Speaker is one person's Spotify on the speaker.
type Speaker interface {
	Source
	// Activate makes the speaker what their Spotify plays on.
	Activate(ctx context.Context) error
	// Claim also has it go on with what they last had, and returns once that sounds.
	Claim(ctx context.Context) error
	// Release stops it and lets the speaker go.
	Release(ctx context.Context) error
	Seek(ctx context.Context, positionMS int) error
	Shuffle(ctx context.Context, on bool) error
	Repeat(ctx context.Context, mode string) error
}

type Server struct {
	Registry *devices.Registry
	Accounts *accounts.Store
	// Speakers is everyone's own Spotify on the speaker, by device key name.
	Speakers map[string]Speaker
	// Reveal lets the phones at home find a person's Spotify on the network, or not.
	Reveal  func(ctx context.Context, person string, on bool) error
	AirPlay Source
	// Library is each person's own Spotify, and starts what they pick from it.
	Library *spotify.Client

	mu sync.Mutex
	// sources is what AirPlay and each person's Spotify do, by state.AirPlay or the person.
	sources map[string]state.State
	// holder is the source that has the speaker, or "".
	holder string
	// pausedBy is who paused the holder's Spotify without it being theirs, while they can still undo that, or nil.
	// Every pause has a pointer of its own.
	pausedBy *string
	// level is what every Spotify plays at, or nil until one has told. heard is
	// whose played last, or "" once they left, and since when.
	level    *int
	heard    string
	since    time.Time
	changed  chan struct{}
	stopping chan struct{}
}

// Handler serves the API until ctx ends, which also ends its event streams.
func (s *Server) Handler(ctx context.Context) http.Handler {
	s.changed = make(chan struct{})
	s.stopping = make(chan struct{})
	context.AfterFunc(ctx, func() { close(s.stopping) })
	s.sources = map[string]state.State{}

	mux := http.NewServeMux()
	handle := func(pattern string, answer func(*http.Request, string) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
			reply, err := answer(r, deviceOf(r))
			if err != nil {
				fail(w, err)
				return
			}
			respond(w, http.StatusOK, reply)
		})
	}
	handle("GET /v1/player", s.player)
	mux.HandleFunc("GET /v1/events", s.events)
	mux.HandleFunc("GET "+artworkPath, s.artwork)
	handle("POST /v1/speaker", s.claim)
	handle("DELETE /v1/speaker", s.release)
	handle("POST /v1/player/play", s.play)
	handle("POST /v1/player/pause", s.pause)
	handle("POST /v1/player/next", s.transport(Source.Next))
	handle("POST /v1/player/previous", s.transport(Source.Previous))
	handle("POST /v1/player/volume", s.volume)
	handle("POST /v1/player/seek", s.seek)
	handle("POST /v1/player/shuffle", s.shuffle)
	handle("POST /v1/player/repeat", s.repeat)
	handle("GET /v1/library/playlists", s.playlists)
	handle("GET /v1/library/recent", s.recent)
	handle("GET /v1/account", s.account)
	handle("POST /v1/account/login", s.login)
	handle("POST /v1/account", s.connect)
	handle("DELETE /v1/account", s.disconnect)
	handle("POST /v1/account/token", s.token)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusNotFound, map[string]string{"error": "unknown endpoint"})
	})
	return s.keyed(mux)
}

type deviceKey struct{}

func deviceOf(r *http.Request) string {
	name, _ := r.Context().Value(deviceKey{}).(string)
	return name
}

func (s *Server) keyed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		device, err := s.Registry.Verify(r.Header.Get("Authorization"))
		switch {
		case errors.Is(err, devices.ErrUnreadable):
			respond(w, http.StatusServiceUnavailable, map[string]string{"detail": "The list of keys cannot be read"})
		case err != nil:
			w.Header().Set("WWW-Authenticate", "Bearer")
			respond(w, http.StatusUnauthorized, map[string]string{"detail": "device key required"})
		case !device.Allows(service):
			respond(w, http.StatusForbidden, map[string]string{"detail": "service not granted"})
		default:
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), deviceKey{}, device.Name)))
		}
	})
}

// Watch follows every source until ctx ends. When one takes the speaker, the
// others that play are paused.
func (s *Server) Watch(ctx context.Context) {
	take := func(source string, now state.State) {
		losers, off := s.take(source, now)
		for _, loser := range losers {
			go func() {
				ctx, cancel := context.WithTimeout(ctx, commandLimit)
				defer cancel()
				if err := s.control(loser).Pause(ctx); err != nil {
					log.Printf("could not pause %s: %v", loser, err)
				}
			}()
		}
		if off {
			go s.setLevel(ctx, source)
		}
	}
	go s.AirPlay.Follow(ctx, func(now state.State) { take(state.AirPlay, now) })
	for person, speaker := range s.Speakers {
		reveal := s.reveal(ctx, person)
		go speaker.Follow(ctx, func(now state.State) {
			take(person, now)
			reveal(now)
		})
	}
}

// take records what a source does now, and returns those that have to stop for
// it, and whether it has to be set to the speaker's level. A source has the
// speaker from when it sounds, or while no other wants it, so picking BlueRelief
// in Spotify, where a paused song is loaded, does not cut anyone off.
func (s *Server) take(source string, now state.State) (losers []string, off bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.sources[source]
	if now.Source.Kind == "" {
		// One that is down, for an update perhaps, has not lost its sign-in.
		now.Source.SignedIn = was.Source.SignedIn
	}
	s.sources[source] = now
	switch {
	case plays(now) && !plays(was):
		s.holder, s.pausedBy = source, nil
		for other, doing := range s.sources {
			if other != source && plays(doing) {
				losers = append(losers, other)
			}
		}
	case now.Source.Active && s.holder == "":
		s.holder = source
	case !now.Source.Active && s.holder == source:
		s.holder, s.pausedBy = "", nil
		for other, doing := range s.sources {
			if doing.Source.Active && (s.holder == "" || other < s.holder) {
				s.holder = other
			}
		}
	}
	if source != state.AirPlay {
		off = s.offLevel(source, was, now)
	}
	s.tell()
	return losers, off
}

// tell has everyone who waits look at the speaker again.
func (s *Server) tell() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// offLevel keeps every Spotify at one level, and says when this one has to be
// set to it. Each has a volume of its own, and when it takes the speaker the
// phone it comes from sends the one that it remembers, just before the music or
// just after. So what a Spotify tells is the level only once it has been heard
// for a while. AirPlay has a scale of its own.
func (s *Server) offLevel(person string, was, now state.State) bool {
	if !now.Source.Active && s.heard == person {
		s.heard = ""
	}
	volume, before := now.Settings.VolumePercent, was.Settings.VolumePercent
	if !now.Source.Active || volume == nil {
		return false
	}
	// What plays when this server starts has the right level.
	found := s.heard == "" && was.Source.Kind == "" && plays(now)
	started := plays(now) && s.heard != person
	theirs := s.heard == person && time.Since(s.since) > ownLevelAfter
	if started {
		s.heard, s.since = person, time.Now()
	}
	if s.level == nil || found || theirs {
		s.level = volume
		return false
	}
	return *volume != *s.level && (started || !was.Source.Active || before == nil || *before != *volume)
}

// setLevel sets a person's Spotify to the speaker's level.
func (s *Server) setLevel(ctx context.Context, person string) {
	s.mu.Lock()
	level := *s.level
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, commandLimit)
	defer cancel()
	if err := s.Speakers[person].Volume(ctx, level); err != nil {
		log.Printf("could not set the level of %s: %v", person, err)
	}
}

func (s *Server) control(source string) Source {
	if source == state.AirPlay {
		return s.AirPlay
	}
	return s.Speakers[source]
}

// own is the caller's own Spotify on the speaker, and what it does.
func (s *Server) own(caller string) (Speaker, state.Source, error) {
	speaker, has := s.Speakers[caller]
	if !has {
		return nil, state.Source{}, &problem{http.StatusConflict, "BlueRelief has no Spotify for you"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.sources[caller].Source
	if now.Kind == "" {
		return nil, state.Source{}, soloist.ErrDown
	}
	return speaker, now, nil
}

// claim gives the speaker to the caller's own Spotify, and answers once that
// sounds. Until it is signed in here they choose BlueRelief in Spotify, which
// does the same.
func (s *Server) claim(r *http.Request, caller string) (any, error) {
	speaker, now, err := s.own(caller)
	if err != nil {
		return nil, err
	}
	if !now.SignedIn {
		return map[string]bool{"choose": true}, nil
	}
	// A phone that is locked meanwhile does not stop it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), claimLimit)
	defer cancel()
	if err = speaker.Claim(ctx); errors.Is(err, soloist.ErrNothing) {
		err = s.playRecent(ctx, caller)
	}
	if err != nil && ctx.Err() != nil {
		err = errors.New("Spotify did not start")
	}
	return map[string]bool{"choose": false}, err
}

// release takes the caller's own Spotify off the speaker, which is then nobody's
// or whose music waits there. It stays signed in, so a claim brings it back.
func (s *Server) release(r *http.Request, caller string) (any, error) {
	speaker, now, err := s.own(caller)
	if err != nil || !now.Active {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), commandLimit)
	defer cancel()
	return nil, speaker.Release(ctx)
}

// playRecent starts what the caller last played, and returns once that sounds.
func (s *Server) playRecent(ctx context.Context, caller string) error {
	recent, err := s.Library.Recent(ctx, caller)
	if err != nil {
		return err
	}
	if len(recent) == 0 {
		return &problem{http.StatusConflict, "Nothing to play"}
	}
	var tracks []string
	for _, track := range recent {
		tracks = append(tracks, track.URI)
	}
	if err := s.Library.Play(ctx, caller, "", tracks); err != nil {
		return err
	}
	for {
		s.mu.Lock()
		sounds, changed := plays(s.sources[caller]), s.changed
		s.mu.Unlock()
		if sounds {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// reveal keeps a person's Spotify on the home network for as long as nobody is
// signed in to it, so they can always choose it. Signed in, it is in their own
// Spotify's list of devices instead: every BlueRelief has the same name and
// device ID, and a phone that finds two on the network cannot tell them apart.
func (s *Server) reveal(ctx context.Context, person string) func(now state.State) {
	latest := make(chan bool, 1)
	go func() {
		var on, known bool
		var again <-chan time.Time
		for {
			select {
			case next := <-latest:
				if known && next == on {
					continue
				}
				on, known = next, true
				if !on {
					again = time.After(hideAfter)
					continue
				}
			case <-again:
			case <-ctx.Done():
				return
			}
			again = nil
			limited, cancel := context.WithTimeout(ctx, commandLimit)
			if err := s.Reveal(limited, person, on); err != nil {
				log.Printf("could not show or hide the speaker of %s: %v", person, err)
				again = time.After(revealAgain)
			}
			cancel()
		}
	}()
	return func(now state.State) {
		// One that is down does not say.
		if now.Source.Kind == "" {
			return
		}
		select {
		case <-latest:
		default:
		}
		latest <- !now.Source.SignedIn
	}
}

func plays(source state.State) bool { return source.Source.Active && source.Playback.Sounds }

// Prune forgets the Spotify accounts of revoked device keys, now and every hour.
func (s *Server) Prune(ctx context.Context) {
	for {
		if names, err := s.Registry.Names(); err == nil {
			if err := s.Accounts.Keep(names); err != nil {
				log.Printf("could not forget revoked accounts: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// seen names the source a caller has before them, or "" when there is none:
// what the speaker plays, or else their own. Someone else's that is paused is
// not in their way, unless they have just paused it themselves.
func (s *Server) seen(caller string) string {
	holder := s.holder
	undo := s.pausedBy != nil && *s.pausedBy == caller
	if holder == "" || holder == caller || holder == state.AirPlay || plays(s.sources[holder]) || undo {
		return holder
	}
	if s.sources[caller].Source.Active {
		return caller
	}
	return ""
}

// Player is the wire's picture of the speaker. PositionMS is as of the moment it was sent.
type Player struct {
	Source string `json:"source,omitempty"`
	// Person is whose Spotify it is, by device key name.
	Person string `json:"person,omitempty"`
	// Sender is the phone that an AirPlay comes from.
	Sender string `json:"sender,omitempty"`
	// Ready is whether the caller's own Spotify is signed in on the speaker.
	Ready      bool `json:"ready"`
	IsPlaying  bool `json:"is_playing"`
	PositionMS int  `json:"position_ms"`
	// Speed is what the position runs at, unless that is 1.
	Speed   *float64 `json:"speed,omitempty"`
	Volume  *int     `json:"volume,omitempty"`
	Shuffle bool     `json:"shuffle"`
	Repeat  string   `json:"repeat"`
	Track   *Track   `json:"track,omitempty"`
}

type Track struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Artists    []string `json:"artists"`
	Album      string   `json:"album,omitempty"`
	DurationMS int      `json:"duration_ms,omitempty"`
	// Artwork is a public URL, or a path on this server that wants the device key.
	Artwork string `json:"artwork,omitempty"`
}

// shows is whether next is what a phone that was sent p shows after this time:
// the position runs on there by itself.
func (p Player) shows(next Player, after time.Duration) bool {
	if p.IsPlaying {
		speed := 1.0
		if p.Speed != nil {
			speed = *p.Speed
		}
		p.PositionMS += int(float64(after.Milliseconds()) * speed)
		if p.Track != nil && p.Track.DurationMS > 0 {
			p.PositionMS = min(p.PositionMS, p.Track.DurationMS)
		}
	}
	if off := next.PositionMS - p.PositionMS; -drift < off && off < drift {
		p.PositionMS = next.PositionMS
	}
	return reflect.DeepEqual(p, next)
}

// now is the caller's picture as of this moment, and what closes when it changes.
func (s *Server) now(caller string) (Player, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	holder := s.seen(caller)
	player := Player{Source: holder, Repeat: "off", Ready: s.sources[caller].Source.SignedIn}
	if holder == "" {
		// What their Spotify will play at when they start it.
		player.Volume = s.volumeOf(caller)
		return player, s.changed
	}
	current := s.sources[holder]
	player.Volume = s.volumeOf(holder)
	player.IsPlaying = current.Playback.IsPlaying
	player.PositionMS = current.PositionMS(time.Now())
	if speed := current.Playback.Speed; player.IsPlaying && speed != 1 {
		player.Speed = &speed
	}
	if holder == state.AirPlay {
		player.Sender = current.Source.Sender
	} else {
		player.Source, player.Person = state.Spotify, holder
		player.Shuffle = current.Settings.Shuffle
		if current.Settings.Repeat != "" {
			player.Repeat = current.Settings.Repeat
		}
	}
	if track := current.Track; track != nil && track.Name != "" {
		shown := Track{ID: track.ID, Title: track.Name, Artists: track.Artists, Album: track.Album,
			DurationMS: track.DurationMS, Artwork: track.Cover}
		if len(shown.Artists) == 0 {
			shown.Artists = []string{}
			if track.ShowName != "" {
				shown.Artists = []string{track.ShowName}
			}
		}
		if holder == state.AirPlay && track.Cover != "" {
			shown.Artwork = artworkPath + "?rev=" + url.QueryEscape(filepath.Base(track.Cover))
		}
		player.Track = &shown
	}
	return player, s.changed
}

// volumeOf is what a source plays at, or will: a Spotify that is silent gets the
// speaker's level when it starts.
func (s *Server) volumeOf(source string) *int {
	now := s.sources[source]
	if source == state.AirPlay || now.Settings.VolumePercent == nil || s.level == nil || plays(now) {
		return now.Settings.VolumePercent
	}
	return s.level
}

func (s *Server) player(_ *http.Request, caller string) (any, error) {
	player, _ := s.now(caller)
	return player, nil
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	stream := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()
	var sent Player
	var at time.Time
	for {
		player, changed := s.now(deviceOf(r))
		if now := time.Now(); at.IsZero() || !sent.shows(player, now.Sub(at)) {
			data, err := json.Marshal(player)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "event: player\ndata: %s\n\n", data); err != nil || stream.Flush() != nil {
				return
			}
			sent, at = player, now
		}
		for waiting := true; waiting; {
			select {
			case <-changed:
				time.Sleep(settling)
				waiting = false
			case <-ping.C:
				// A key revoked meanwhile ends its stream.
				if device, err := s.Registry.Verify(r.Header.Get("Authorization")); errors.Is(err, devices.ErrUnknown) || err == nil && !device.Allows(service) {
					return
				}
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || stream.Flush() != nil {
					return
				}
			case <-r.Context().Done():
				return
			case <-s.stopping:
				return
			}
		}
	}
}

func (s *Server) artwork(w http.ResponseWriter, _ *http.Request) {
	var cover string
	s.mu.Lock()
	if track := s.sources[state.AirPlay].Track; track != nil {
		cover = track.Cover
	}
	s.mu.Unlock()
	data, err := os.ReadFile(cover)
	if err != nil {
		respond(w, http.StatusNotFound, map[string]string{"error": "no artwork"})
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// source is what a caller's controls act on: what they see, or else their own.
func (s *Server) source(caller string) (Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source := s.seen(caller)
	if source == "" {
		source = caller
	}
	if _, has := s.Speakers[source]; !has && source != state.AirPlay {
		return nil, &problem{http.StatusConflict, "Nothing is on"}
	}
	return s.control(source), nil
}

func (s *Server) transport(command func(Source, context.Context) error) func(*http.Request, string) (any, error) {
	return func(r *http.Request, caller string) (any, error) {
		source, err := s.source(caller)
		if err != nil {
			return nil, err
		}
		return nil, command(source, r.Context())
	}
}

// pause stops what the caller sees. Someone else's Spotify then stays before
// them for a while. That is noted first: their page may hear that it has stopped
// before Spotify answers.
func (s *Server) pause(r *http.Request, caller string) (any, error) {
	s.mu.Lock()
	if s.holder != caller && s.holder != state.AirPlay && plays(s.sources[s.holder]) {
		s.pausedBy = &caller
		time.AfterFunc(undoFor, func() { s.letGo(&caller) })
	}
	s.mu.Unlock()
	reply, err := s.transport(Source.Pause)(r, caller)
	if err != nil {
		s.letGo(&caller)
	}
	return reply, err
}

// letGo ends what a pause has kept before the one who made it.
func (s *Server) letGo(pausedBy *string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pausedBy == pausedBy {
		s.pausedBy = nil
		s.tell()
	}
}

// play resumes what is on the speaker, or starts a playlist or tracks from the
// caller's own library, which gives it to their Spotify.
func (s *Server) play(r *http.Request, caller string) (any, error) {
	var wanted struct {
		Context string   `json:"context"`
		Tracks  []string `json:"tracks"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.Context == "" && len(wanted.Tracks) == 0 {
		return s.transport(Source.Play)(r, caller)
	}
	speaker, now, err := s.own(caller)
	switch {
	case err != nil:
		return nil, err
	case !now.SignedIn:
		return nil, soloist.ErrSignedOut
	case !now.Active:
		if err := speaker.Activate(r.Context()); err != nil {
			return nil, err
		}
	}
	return nil, s.Library.Play(r.Context(), caller, wanted.Context, wanted.Tracks)
}

func (s *Server) volume(r *http.Request, caller string) (any, error) {
	var wanted struct {
		Percent *int `json:"percent"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.Percent == nil || *wanted.Percent < 0 || *wanted.Percent > 100 {
		return nil, invalid("percent must be 0 to 100")
	}
	source, err := s.source(caller)
	if err != nil {
		return nil, err
	}
	if _, is := source.(Speaker); is {
		s.mu.Lock()
		s.level = wanted.Percent
		s.mu.Unlock()
	}
	return nil, source.Volume(r.Context(), *wanted.Percent)
}

func (s *Server) seek(r *http.Request, caller string) (any, error) {
	var wanted struct {
		PositionMS *int `json:"position_ms"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.PositionMS == nil || *wanted.PositionMS < 0 {
		return nil, invalid("position_ms must be 0 or more")
	}
	return nil, s.spotifyOnly(caller, func(speaker Speaker) error {
		return speaker.Seek(r.Context(), *wanted.PositionMS)
	})
}

func (s *Server) shuffle(r *http.Request, caller string) (any, error) {
	var wanted struct {
		On *bool `json:"on"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.On == nil {
		return nil, invalid("on must be true or false")
	}
	return nil, s.spotifyOnly(caller, func(speaker Speaker) error {
		return speaker.Shuffle(r.Context(), *wanted.On)
	})
}

func (s *Server) repeat(r *http.Request, caller string) (any, error) {
	var wanted struct {
		Mode string `json:"mode"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.Mode != "off" && wanted.Mode != "context" && wanted.Mode != "track" {
		return nil, invalid("mode must be off, context or track")
	}
	return nil, s.spotifyOnly(caller, func(speaker Speaker) error {
		return speaker.Repeat(r.Context(), wanted.Mode)
	})
}

func (s *Server) spotifyOnly(caller string, command func(Speaker) error) error {
	source, err := s.source(caller)
	if err != nil {
		return err
	}
	speaker, is := source.(Speaker)
	if !is {
		return &problem{http.StatusConflict, "AirPlay cannot do that"}
	}
	return command(speaker)
}

func (s *Server) playlists(r *http.Request, caller string) (any, error) {
	playlists, err := s.Library.Playlists(r.Context(), caller)
	return map[string]any{"playlists": playlists}, err
}

func (s *Server) recent(r *http.Request, caller string) (any, error) {
	tracks, err := s.Library.Recent(r.Context(), caller)
	return map[string]any{"tracks": tracks}, err
}

type connection struct {
	Account *accounts.Account `json:"account"`
}

func (s *Server) account(_ *http.Request, caller string) (any, error) {
	if account, connected := s.Accounts.Of(caller); connected {
		return connection{&account}, nil
	}
	return connection{}, nil
}

func (s *Server) login(_ *http.Request, caller string) (any, error) {
	page, err := s.Accounts.Begin(caller)
	return map[string]string{"url": page}, err
}

func (s *Server) connect(r *http.Request, caller string) (any, error) {
	var wanted struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	account, err := s.Accounts.Finish(r.Context(), caller, wanted.Code, wanted.State)
	if err != nil {
		return nil, err
	}
	s.Library.Forget(caller)
	return connection{&account}, nil
}

func (s *Server) disconnect(_ *http.Request, caller string) (any, error) {
	s.Library.Forget(caller)
	return connection{}, s.Accounts.Remove(caller)
}

// token lends the caller's own access token, good for up to an hour, to Incandenza's DJ.
// refused is one that Spotify has just turned down.
func (s *Server) token(r *http.Request, caller string) (any, error) {
	var held struct {
		Refused string `json:"refused"`
	}
	if err := decode(r, &held); err != nil {
		return nil, err
	}
	token, err := s.Accounts.AccessToken(r.Context(), caller, held.Refused)
	return map[string]string{"access_token": token}, err
}

type problem struct {
	status  int
	message string
}

func (p *problem) Error() string { return p.message }

func invalid(message string) error { return &problem{http.StatusBadRequest, message} }

// decode reads a JSON object; no body is an empty one.
func decode(r *http.Request, into any) error {
	if r.ContentLength == 0 {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(into); err != nil {
		return invalid("body must be a JSON object")
	}
	return nil
}

// fail never answers 401 or 403: those are the device key's, and Spotify's own go out as 502.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var known *problem
	var refusal *spotify.Refusal
	switch {
	case errors.As(err, &known):
		status = known.status
	case errors.Is(err, accounts.ErrNotConnected), errors.Is(err, spotify.ErrNoSpeaker), errors.Is(err, soloist.ErrSignedOut):
		status = http.StatusConflict
	case errors.Is(err, accounts.ErrLogin):
		status = http.StatusBadRequest
	case errors.As(err, &refusal) && refusal.Status == http.StatusTooManyRequests:
		status = http.StatusTooManyRequests
	}
	message := err.Error()
	if status == http.StatusBadGateway && refusal == nil && !strings.HasPrefix(message, "Spotify") && !strings.HasPrefix(message, "AirPlay") {
		log.Printf("request failed: %v", err)
	}
	respond(w, status, map[string]string{"error": message})
}

func respond(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
