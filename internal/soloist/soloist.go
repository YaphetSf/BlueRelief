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

// ErrNothing means their Spotify has nothing to go on with.
var ErrNothing = errors.New("Nothing to resume")

const (
	retry        = 2 * time.Second
	commandLimit = 5 * time.Second
	messageLimit = 1 << 20
	askLimit     = 3
)

// quiet is how long a claimed speaker may load nothing before it is asked to play again.
var quiet = time.Second

type Player struct {
	// Name is whose it is.
	Name string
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
				log.Printf("the Soloist of %s is back", p.Name)
				down = false
			}
			report(now)
		})
		if ctx.Err() != nil {
			return
		}
		if !down {
			log.Printf("lost the Soloist of %s: %v", p.Name, err)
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

// Claim makes the speaker what their Spotify plays on, has it go on with what
// they last had, and returns once that sounds. A song that comes along from a
// phone is only loaded when it was paused there, so it is asked to play then.
func (p Player) Claim(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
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
	if err := wsjson.Write(ctx, conn, command{Type: "command", Command: "activate"}); err != nil {
		return ErrDown
	}
	var now event
	var still <-chan time.Time
	last, asked := "", 0
	for {
		ask := true
		select {
		case <-still:
		case next, open := <-heard:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !open {
				return ErrDown
			}
			if next.Type == "error" {
				if err := refusal(next.Message); asked == 0 || errors.Is(err, ErrSignedOut) {
					return err
				}
				return ErrNothing
			}
			now.add(next.event)
			if !now.active() {
				continue
			}
			if now.sounds {
				return nil
			}
			status := "idle"
			if now.Status != nil {
				status = *now.Status
			}
			if status == last {
				continue
			}
			// One that loads gets the time it needs.
			last, ask, still = status, status == "paused", nil
			if status != "buffering" {
				still = time.After(quiet)
			}
		}
		if !ask {
			continue
		}
		if asked == askLimit {
			return ErrNothing
		}
		asked++
		if err := wsjson.Write(ctx, conn, command{Type: "command", Command: "play"}); err != nil {
			return ErrDown
		}
		still = time.After(quiet)
	}
}

// Activate makes the speaker what their Spotify plays on, and starts nothing.
func (p Player) Activate(ctx context.Context) error {
	return p.command(ctx, command{Command: "activate"})
}

// Release stops their Spotify on the speaker and has it play there no longer. It stays signed in.
func (p Player) Release(ctx context.Context) error {
	return p.command(ctx, command{Command: "pause"}, command{Command: "deactivate"})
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

	// sounds is whether music was last heard: buffering, which comes between two
	// songs and before a paused one that is only loaded, does not change it.
	sounds bool
}

type position struct {
	MS          int     `json:"position_ms"`
	TimestampMS int64   `json:"timestamp_ms"`
	Speed       float64 `json:"speed"`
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
			DurationMS int `json:"duration_ms"`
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
	if next.Status != nil && *next.Status != "buffering" {
		e.sounds = *next.Status == "playing"
	}
	return changed
}

func take[T any](held **T, next *T) bool {
	if next == nil {
		return false
	}
	*held = next
	return true
}

func (e event) active() bool { return is(e.LoggedIn) && is(e.IsActive) }

func (e event) state() state.State {
	now := state.State{
		Source:   state.Source{Kind: state.Spotify, Active: e.active(), SignedIn: is(e.LoggedIn)},
		Playback: state.Playback{Sounds: e.sounds},
	}
	if e.Status != nil {
		// Between two tracks Soloist buffers; the music has not stopped.
		now.Playback.IsPlaying = *e.Status == "playing" || *e.Status == "buffering"
	}
	if e.Position != nil {
		now.Playback.PositionMS = e.Position.MS
		now.Playback.PositionUpdatedAt = time.UnixMilli(e.Position.TimestampMS)
		now.Playback.Speed = e.Position.Speed
	}
	now.Settings.VolumePercent = e.Volume
	if e.Options != nil {
		now.Settings.Shuffle, now.Settings.Repeat = e.Options.Shuffle, e.Options.Repeat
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
		if track.Cover == "" || cover.Size == "large" {
			track.Cover = cover.URL
		}
	}
	return track
}

func is(flag *bool) bool { return flag != nil && *flag }
