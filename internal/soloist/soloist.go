// Package soloist follows and controls Spotify Soloist, one person's Spotify
// Connect client on the speaker, over its local WebSocket.
package soloist

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"bluerelief/internal/state"
)

// ErrSignedOut means its person has not picked BlueRelief in Spotify yet, or its sign-in was lost.
var ErrSignedOut = errors.New("Choose BlueRelief in Spotify first")

// ErrDown means Soloist itself does not answer.
var ErrDown = errors.New("Spotify is not running on BlueRelief")

const (
	retry        = 2 * time.Second
	startLimit   = 1500 * time.Millisecond
	commandLimit = 5 * time.Second
	messageLimit = 1 << 20
)

type Player struct {
	// Data is Soloist's --data-dir, where it writes the address of its WebSocket.
	Data string
}

func (p Player) dial(ctx context.Context) (*websocket.Conn, error) {
	var addr [2]string
	for i, name := range []string{"ws.addr", "ws.port"} {
		text, err := os.ReadFile(filepath.Join(p.Data, name))
		if err != nil {
			return nil, err
		}
		addr[i] = strings.TrimSpace(string(text))
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+net.JoinHostPort(addr[0], addr[1]), nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(messageLimit)
	return conn, nil
}

// Follow reports what Spotify does on the speaker, on every change, until ctx ends.
func (p Player) Follow(ctx context.Context, report func(state.State)) {
	for down := false; ; {
		err := p.listen(ctx, func(now state.State) {
			if down {
				log.Print("Soloist is back")
				down = false
			}
			report(now)
		})
		if ctx.Err() != nil {
			return
		}
		if !down {
			log.Printf("lost Soloist: %v", err)
			down = true
			report(state.State{})
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

func (p Player) listen(ctx context.Context, report func(state.State)) error {
	conn, err := p.dial(ctx)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	var now event
	for {
		var next event
		if err := wsjson.Read(ctx, conn, &next); err != nil {
			return err
		}
		if now.add(next) {
			report(now.state())
		}
	}
}

// Claim makes the speaker what their Spotify plays on, and has it play. A song
// that is on elsewhere comes along; where there is nothing to play, it stays quiet.
func (p Player) Claim(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, commandLimit)
	defer cancel()
	conn, err := p.dial(ctx)
	if err != nil {
		return ErrDown
	}
	defer conn.CloseNow()
	heard := make(chan reply)
	go func() {
		defer close(heard)
		for {
			var next reply
			if wsjson.Read(ctx, conn, &next) != nil {
				return
			}
			select {
			case heard <- next:
			case <-ctx.Done():
				return
			}
		}
	}()
	var now event
	for _, asked := range []string{"activate", "play"} {
		if err := wsjson.Write(ctx, conn, command{Type: "command", Command: asked}); err != nil {
			return ErrDown
		}
		for limit := time.After(startLimit); limit != nil; {
			select {
			case next, open := <-heard:
				if !open {
					return ErrDown
				}
				if next.Type == "error" {
					if asked == "play" {
						return nil
					}
					return refusal(next.Message)
				}
				now.add(next.event)
				if on := now.state(); on.Source.Active && on.Playback.IsPlaying {
					return nil
				}
			case <-limit:
				limit = nil
			}
		}
	}
	return nil
}

func (p Player) Play(ctx context.Context) error  { return p.command(ctx, command{Command: "play"}) }
func (p Player) Pause(ctx context.Context) error { return p.command(ctx, command{Command: "pause"}) }
func (p Player) Next(ctx context.Context) error  { return p.command(ctx, command{Command: "skip_next"}) }
func (p Player) Previous(ctx context.Context) error {
	return p.command(ctx, command{Command: "skip_prev"})
}

func (p Player) Volume(ctx context.Context, percent int) error {
	return p.command(ctx, command{Command: "set_volume", Volume: &percent})
}

func (p Player) Seek(ctx context.Context, positionMS int) error {
	return p.command(ctx, command{Command: "seek", PositionMS: &positionMS})
}

func (p Player) Shuffle(ctx context.Context, on bool) error {
	return p.command(ctx, command{Command: "set_shuffle", Enabled: &on})
}

// Repeat takes off, context or track. Soloist keeps the two repeats apart, and
// wants the one that ends turned off first.
func (p Player) Repeat(ctx context.Context, mode string) error {
	all, one := mode == "context", mode == "track"
	first := command{Command: "set_repeat_track", Enabled: &one}
	second := command{Command: "set_repeat_context", Enabled: &all}
	if one {
		first, second = second, first
	}
	return p.command(ctx, first, second)
}

type command struct {
	Type       string `json:"type"`
	Command    string `json:"command"`
	Volume     *int   `json:"volume,omitempty"`
	PositionMS *int   `json:"position_ms,omitempty"`
	Enabled    *bool  `json:"enabled,omitempty"`
}

// command has a connection of its own, so an answer on it is to what it asked.
func (p Player) command(ctx context.Context, commands ...command) error {
	ctx, cancel := context.WithTimeout(ctx, commandLimit)
	defer cancel()
	conn, err := p.dial(ctx)
	if err != nil {
		return ErrDown
	}
	defer conn.CloseNow()
	for _, asked := range commands {
		asked.Type = "command"
		if err := wsjson.Write(ctx, conn, asked); err != nil {
			return ErrDown
		}
		if err := answer(ctx, conn, asked.Command); err != nil {
			return err
		}
	}
	return nil
}

func answer(ctx context.Context, conn *websocket.Conn, asked string) error {
	for {
		var next reply
		if err := wsjson.Read(ctx, conn, &next); err != nil {
			return fmt.Errorf("Spotify did not answer %s", asked)
		}
		switch {
		case next.Type == "command_result" && next.Command == asked:
			return nil
		case next.Type == "error":
			return refusal(next.Message)
		}
	}
}

func refusal(message string) error {
	if strings.Contains(message, "requires authentication") {
		return ErrSignedOut
	}
	return fmt.Errorf("Spotify: %s", message)
}

// reply is whatever Soloist sends: an answer to a command, or an event.
type reply struct {
	event
	Type    string `json:"type"`
	Command string `json:"command"`
	Message string `json:"message"`
}

// event is any of Soloist's: each carries the fields that changed, and
// playback_state all of them.
type event struct {
	LoggedIn *bool     `json:"logged_in"`
	IsActive *bool     `json:"is_active"`
	Status   *string   `json:"status"`
	Volume   *int      `json:"volume"`
	Item     *entity   `json:"item"`
	Position *position `json:"position"`
	Options  *struct {
		Shuffle bool   `json:"shuffle"`
		Repeat  string `json:"repeat"`
	} `json:"options"`
}

type position struct {
	MS          int   `json:"position_ms"`
	TimestampMS int64 `json:"timestamp_ms"`
}

type entity struct {
	URI         string `json:"uri"`
	Type        string `json:"entity_type"`
	Decorations struct {
		Identity struct {
			Name string `json:"name"`
		} `json:"identity"`
		Visual struct {
			Cover []struct {
				URL  string `json:"url"`
				Size string `json:"size"`
			} `json:"cover"`
		} `json:"visual_identity"`
		Parent   *link  `json:"parent"`
		Creators []link `json:"creators"`
		Playback struct {
			DurationMS *int `json:"duration_ms"`
		} `json:"playback"`
	} `json:"decorations"`
}

type link struct {
	Entity entity `json:"entity"`
}

// add takes over what next carries, and says whether that was anything.
func (e *event) add(next event) (changed bool) {
	changed = take(&e.LoggedIn, next.LoggedIn) || changed
	changed = take(&e.IsActive, next.IsActive) || changed
	changed = take(&e.Status, next.Status) || changed
	changed = take(&e.Volume, next.Volume) || changed
	changed = take(&e.Item, next.Item) || changed
	changed = take(&e.Position, next.Position) || changed
	changed = take(&e.Options, next.Options) || changed
	return changed
}

func take[T any](held **T, next *T) bool {
	if next == nil {
		return false
	}
	*held = next
	return true
}

func (e event) state() state.State {
	now := state.State{Source: state.Source{
		Kind:     state.Spotify,
		Active:   is(e.LoggedIn) && is(e.IsActive),
		SignedIn: is(e.LoggedIn),
	}}
	if e.Status != nil {
		// Between two tracks Soloist buffers; the music has not stopped.
		now.Playback.IsPlaying = *e.Status == "playing" || *e.Status == "buffering"
	}
	if e.Position != nil {
		now.Playback.PositionMS = &e.Position.MS
		now.Playback.PositionUpdatedAt = time.UnixMilli(e.Position.TimestampMS)
	}
	now.Settings.VolumePercent = e.Volume
	if e.Options != nil {
		now.Settings.Shuffle, now.Settings.Repeat = &e.Options.Shuffle, &e.Options.Repeat
	}
	if e.Item != nil && e.Item.URI != "" {
		now.Track = e.Item.track()
	}
	return now
}

func (e entity) track() *state.Track {
	about := e.Decorations
	track := &state.Track{
		ID:         e.URI[strings.LastIndex(e.URI, ":")+1:],
		Name:       about.Identity.Name,
		DurationMS: about.Playback.DurationMS,
	}
	for _, creator := range about.Creators {
		track.Artists = append(track.Artists, creator.Entity.Decorations.Identity.Name)
	}
	if about.Parent != nil {
		if name := about.Parent.Entity.Decorations.Identity.Name; e.Type == "episode" {
			track.ShowName = name
		} else {
			track.Album = name
		}
	}
	for _, cover := range about.Visual.Cover {
		if track.Covers == nil || cover.Size == "large" {
			track.Covers = []string{cover.URL}
		}
	}
	return track
}

func is(flag *bool) bool { return flag != nil && *flag }
