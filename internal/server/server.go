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
	"os"
	"strings"
	"sync"
	"time"

	"bluerelief/internal/accounts"
	"bluerelief/internal/devices"
	"bluerelief/internal/spotify"
	"bluerelief/internal/state"
)

const (
	service      = "music"
	pollInterval = 200 * time.Millisecond
	pingInterval = 15 * time.Second
	bodyLimit    = 64 << 10
	artworkPath  = "/v1/artwork"
)

// Transport is what both sources can do.
type Transport interface {
	Play(ctx context.Context) error
	Pause(ctx context.Context) error
	Next(ctx context.Context) error
	Previous(ctx context.Context) error
	Volume(ctx context.Context, percent int) error
}

type Server struct {
	Registry *devices.Registry
	Accounts *accounts.Store
	Spotify  *spotify.Client
	AirPlay  Transport
	// StatePath and ArtworkPath are what the event scripts write.
	StatePath   string
	ArtworkPath string

	mu       sync.Mutex
	current  state.State
	changed  chan struct{}
	stopping chan struct{}
}

// Handler serves the API until ctx ends, which also ends its event streams.
func (s *Server) Handler(ctx context.Context) http.Handler {
	s.changed = make(chan struct{})
	s.stopping = make(chan struct{})
	context.AfterFunc(ctx, func() { close(s.stopping) })
	s.current, _ = state.Load(s.StatePath)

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
	handle("POST /v1/player/play", s.play)
	handle("POST /v1/player/pause", s.transport(Transport.Pause))
	handle("POST /v1/player/next", s.transport(Transport.Next))
	handle("POST /v1/player/previous", s.transport(Transport.Previous))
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
		device, known := s.Registry.Verify(r.Header.Get("Authorization"))
		switch {
		case !known:
			w.Header().Set("WWW-Authenticate", "Bearer")
			respond(w, http.StatusUnauthorized, map[string]string{"detail": "device key required"})
		case !device.Allows(service):
			respond(w, http.StatusForbidden, map[string]string{"detail": "service not granted"})
		default:
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), deviceKey{}, device.Name)))
		}
	})
}

// Watch follows the state file until ctx ends. When one source takes the
// speaker from the other, it pauses the one that lost it.
func (s *Server) Watch(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var last os.FileInfo
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		info, err := os.Stat(s.StatePath)
		if err != nil || (last != nil && os.SameFile(last, info) && last.ModTime().Equal(info.ModTime())) {
			continue
		}
		fresh, err := state.Load(s.StatePath)
		if err != nil {
			continue
		}
		last = info
		if loser := s.take(fresh); loser != "" {
			go s.pause(ctx, loser)
		}
	}
}

// take makes fresh the current state and names the source that lost the speaker to another.
func (s *Server) take(fresh state.State) (loser string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, now := s.current.Playing(), fresh.Playing()
	s.current = fresh
	close(s.changed)
	s.changed = make(chan struct{})
	if before != "" && now != "" && before != now {
		return before
	}
	return ""
}

func (s *Server) pause(ctx context.Context, source string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var err error
	if source == state.AirPlay {
		err = s.AirPlay.Pause(ctx)
	} else {
		// Only the listener's own account can pause it.
		holder, _, found := s.Accounts.Holder(s.snapshot().Session.UserName)
		if !found {
			return
		}
		err = s.Spotify.Pause(ctx, holder)
	}
	if err != nil {
		log.Printf("could not pause %s: %v", source, err)
	}
}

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

func (s *Server) snapshot() state.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *Server) next() (state.State, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current, s.changed
}

// Player is the wire's picture of the speaker. PositionMS is as of the moment it was sent.
type Player struct {
	Source     string `json:"source,omitempty"`
	IsPlaying  bool   `json:"is_playing"`
	PositionMS int    `json:"position_ms"`
	Volume     *int   `json:"volume,omitempty"`
	Shuffle    bool   `json:"shuffle"`
	Repeat     string `json:"repeat"`
	Track      *Track `json:"track,omitempty"`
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

func picture(current state.State, now time.Time) Player {
	player := Player{
		Source: current.Playing(),
		Volume: current.Settings.VolumePercent,
		Repeat: "off",
	}
	if player.Source == "" {
		return player
	}
	player.IsPlaying = current.Playback.IsPlaying
	player.PositionMS = current.PositionMS(now)
	if player.Source == state.Spotify {
		player.Shuffle = current.Settings.Shuffle != nil && *current.Settings.Shuffle
		if repeat := current.Settings.Repeat; repeat != nil {
			player.Repeat = *repeat
		}
	}
	if track := current.Track; track != nil && track.Name != "" {
		shown := Track{ID: track.ID, Title: track.Name, Artists: track.Artists, Album: track.Album}
		if len(shown.Artists) == 0 {
			shown.Artists = []string{}
			if track.ShowName != "" {
				shown.Artists = []string{track.ShowName}
			}
		}
		if track.DurationMS != nil {
			shown.DurationMS = *track.DurationMS
		}
		if len(track.Covers) > 0 {
			shown.Artwork = track.Covers[0]
		}
		player.Track = &shown
	}
	return player
}

func (s *Server) player(*http.Request, string) (any, error) {
	return picture(s.snapshot(), time.Now()), nil
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	stream := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()
	for {
		current, changed := s.next()
		data, err := json.Marshal(picture(current, time.Now()))
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "event: player\ndata: %s\n\n", data); err != nil || stream.Flush() != nil {
			return
		}
		for waiting := true; waiting; {
			select {
			case <-changed:
				waiting = false
			case <-ping.C:
				// A key revoked meanwhile ends its stream.
				if device, known := s.Registry.Verify(r.Header.Get("Authorization")); !known || !device.Allows(service) {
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

func (s *Server) artwork(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(s.ArtworkPath)
	if err != nil {
		respond(w, http.StatusNotFound, map[string]string{"error": "no artwork"})
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// account the speaker answers to: the listener's when they connected it here,
// otherwise the caller's own.
func (s *Server) speakerAccount(caller string) string {
	if holder, _, found := s.Accounts.Holder(s.snapshot().Session.UserName); found {
		return holder
	}
	return caller
}

// spotifyTransport is Spotify's player as one account.
type spotifyTransport struct {
	client *spotify.Client
	device string
}

func (t spotifyTransport) Play(ctx context.Context) error {
	return t.client.Play(ctx, t.device, "", nil)
}
func (t spotifyTransport) Pause(ctx context.Context) error { return t.client.Pause(ctx, t.device) }
func (t spotifyTransport) Next(ctx context.Context) error  { return t.client.Next(ctx, t.device) }
func (t spotifyTransport) Previous(ctx context.Context) error {
	return t.client.Previous(ctx, t.device)
}
func (t spotifyTransport) Volume(ctx context.Context, percent int) error {
	return t.client.Volume(ctx, t.device, percent)
}

func (s *Server) source(caller string) Transport {
	if s.snapshot().Playing() == state.AirPlay {
		return s.AirPlay
	}
	return spotifyTransport{s.Spotify, s.speakerAccount(caller)}
}

func (s *Server) transport(command func(Transport, context.Context) error) func(*http.Request, string) (any, error) {
	return func(r *http.Request, caller string) (any, error) {
		return nil, command(s.source(caller), r.Context())
	}
}

// play resumes what is on the speaker, or starts a playlist or tracks from the caller's own library.
func (s *Server) play(r *http.Request, caller string) (any, error) {
	var wanted struct {
		Context string   `json:"context"`
		Tracks  []string `json:"tracks"`
	}
	if err := decode(r, &wanted); err != nil {
		return nil, err
	}
	if wanted.Context == "" && len(wanted.Tracks) == 0 {
		return nil, s.source(caller).Play(r.Context())
	}
	return nil, s.Spotify.Play(r.Context(), caller, wanted.Context, wanted.Tracks)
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
	return nil, s.source(caller).Volume(r.Context(), *wanted.Percent)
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
	return nil, s.spotifyOnly(func() error {
		return s.Spotify.Seek(r.Context(), s.speakerAccount(caller), *wanted.PositionMS)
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
	return nil, s.spotifyOnly(func() error {
		return s.Spotify.Shuffle(r.Context(), s.speakerAccount(caller), *wanted.On)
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
	return nil, s.spotifyOnly(func() error {
		return s.Spotify.Repeat(r.Context(), s.speakerAccount(caller), wanted.Mode)
	})
}

func (s *Server) spotifyOnly(command func() error) error {
	if s.snapshot().Playing() == state.AirPlay {
		return &problem{http.StatusConflict, "AirPlay cannot do that"}
	}
	return command()
}

func (s *Server) playlists(r *http.Request, caller string) (any, error) {
	playlists, err := s.Spotify.Playlists(r.Context(), caller)
	return map[string]any{"playlists": playlists}, err
}

func (s *Server) recent(r *http.Request, caller string) (any, error) {
	tracks, err := s.Spotify.Recent(r.Context(), caller)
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
	s.Spotify.Forget(caller)
	return connection{&account}, nil
}

func (s *Server) disconnect(_ *http.Request, caller string) (any, error) {
	s.Spotify.Forget(caller)
	return connection{}, s.Accounts.Remove(caller)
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
	case errors.Is(err, accounts.ErrNotConnected), errors.Is(err, spotify.ErrNoSpeaker):
		status = http.StatusConflict
	case errors.Is(err, accounts.ErrLogin):
		status = http.StatusBadRequest
	case errors.As(err, &refusal) && refusal.Status == http.StatusTooManyRequests:
		status = http.StatusTooManyRequests
	}
	message := err.Error()
	if status == http.StatusBadGateway && refusal == nil && !strings.HasPrefix(message, "Spotify") {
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
