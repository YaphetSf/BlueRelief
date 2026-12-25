package soloist

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"bluerelief/internal/state"
)

const signedIn = `{"type":"auth_state","logged_in":true,"is_active":true,"device_name":"BlueRelief"}`

// What Soloist 2.1.1 sent for a song, shortened.
const song = `{"type":"playback_state","status":"playing","item":{"uri":"spotify:track:t1","entity_type":"track","decorations":{
	"identity":{"name":"Ribbon Factory"},
	"visual_identity":{"cover":[{"url":"small","size":"small"},{"url":"large","size":"large"},{"url":"huge","size":"xlarge"}]},
	"parent":{"entity":{"uri":"spotify:album:a1","entity_type":"album","decorations":{"identity":{"name":"Album"}}}},
	"creators":[{"entity":{"uri":"spotify:artist:m1","entity_type":"artist","decorations":{"identity":{"name":"Madra Salach"}}}}],
	"playback":{"duration_ms":254460,"content_ratings":[]}}},
	"position":{"position_ms":2,"timestamp_ms":1797974180742,"speed":1},"volume":29,"is_active":true,
	"options":{"shuffle":false,"repeat":"off","playback_speed":1,"modes":{"context_enhancement":"NONE"}},
	"available_actions":{"pause":{},"seek_forward":{"step_ms":15000}}}`

// speaker is a Soloist that greets every client with some events and hands each command to answer.
func speaker(t *testing.T, greeting []string, answer func(asked string) []string) Player {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for _, event := range greeting {
			conn.Write(r.Context(), websocket.MessageText, []byte(event))
		}
		for {
			_, asked, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			for _, event := range answer(strings.TrimSpace(string(asked))) {
				conn.Write(r.Context(), websocket.MessageText, []byte(event))
			}
		}
	}))
	t.Cleanup(server.Close)
	return at(t, strings.TrimPrefix(server.URL, "http://"))
}

func at(t *testing.T, addr string) Player {
	t.Helper()
	data := t.TempDir()
	host, port, _ := net.SplitHostPort(addr)
	for name, text := range map[string]string{"ws.addr": host, "ws.port": port} {
		if err := os.WriteFile(filepath.Join(data, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Player{Name: "ding", Data: data}
}

// named is the command in what a client sent.
func named(asked string) string {
	_, name, _ := strings.Cut(asked, `"command":"`)
	name, _, _ = strings.Cut(name, `"`)
	return name
}

func follow(t *testing.T, greeting ...string) state.State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reports := make(chan state.State, len(greeting)+1)
	go speaker(t, greeting, nil).Follow(ctx, func(now state.State) { reports <- now })
	var last state.State
	for range greeting {
		select {
		case last = <-reports:
		case <-ctx.Done():
			t.Fatal("too few reports")
		}
	}
	return last
}

func TestFollowPutsTheEventsTogether(t *testing.T) {
	now := follow(t, signedIn, song)
	if !now.Source.Active || !now.Playback.IsPlaying || !now.Playback.Sounds || now.Playback.PositionMS != 2 ||
		now.Playback.PositionUpdatedAt.UnixMilli() != 1797974180742 || now.Playback.Speed != 1 {
		t.Errorf("playback = %+v", now.Playback)
	}
	if *now.Settings.VolumePercent != 29 || now.Settings.Shuffle || now.Settings.Repeat != "off" {
		t.Errorf("settings = %+v", now.Settings)
	}
	track := now.Track
	if track.ID != "t1" || track.Name != "Ribbon Factory" || track.Album != "Album" || track.DurationMS != 254460 ||
		!slices.Equal(track.Artists, []string{"Madra Salach"}) || track.Cover != "large" {
		t.Errorf("track = %+v", track)
	}

	now = follow(t, signedIn, song, `{"type":"volume_changed","volume":40}`, `{"type":"playback_changed","status":"paused"}`,
		`{"type":"position_sync","position":{"position_ms":9000,"timestamp_ms":1797974190000,"speed":0}}`)
	if now.Playback.IsPlaying || now.Playback.Sounds || now.Playback.PositionMS != 9000 || *now.Settings.VolumePercent != 40 || now.Track.ID != "t1" {
		t.Errorf("after three changes: %+v", now)
	}
	const buffering = `{"type":"playback_changed","status":"buffering"}`
	if now = follow(t, signedIn, song, buffering); !now.Playback.IsPlaying || !now.Playback.Sounds {
		t.Error("buffering between two songs reads as a stop")
	}
	if now = follow(t, signedIn, `{"type":"playback_state","status":"paused"}`, buffering); !now.Playback.IsPlaying || now.Playback.Sounds {
		t.Error("a paused song that is only loaded reads as music")
	}
	if now = follow(t, signedIn, song, `{"type":"device_changed","is_active":false,"device_name":"BlueRelief"}`); now.Source.Active {
		t.Error("another device took over, and the speaker still has it")
	}
	if now = follow(t, signedIn, song, `{"type":"track_changed","item":{"uri":"","entity_type":"","decorations":{}}}`); now.Track != nil {
		t.Errorf("no song reads as %+v", now.Track)
	}
}

func TestAnEpisodeNamesItsShow(t *testing.T) {
	now := follow(t, signedIn, `{"type":"track_changed","item":{"uri":"spotify:episode:e1","entity_type":"episode","decorations":{
		"identity":{"name":"One"},"parent":{"entity":{"entity_type":"show","decorations":{"identity":{"name":"Show"}}}}}}}`)
	if now.Track.ShowName != "Show" || now.Track.Album != "" {
		t.Errorf("track = %+v", now.Track)
	}
}

func TestCommandsAndTheirAnswers(t *testing.T) {
	var asked []string
	player := speaker(t, []string{signedIn, song}, func(command string) []string {
		asked = append(asked, command)
		return []string{`{"type":"command_result","command":"` + named(command) + `"}`}
	})
	ctx := context.Background()
	for _, err := range []error{player.Play(ctx), player.Pause(ctx), player.Next(ctx), player.Previous(ctx), player.Volume(ctx, 0),
		player.Seek(ctx, 5), player.Shuffle(ctx, false), player.Repeat(ctx, "context"), player.Repeat(ctx, "track"), player.Activate(ctx), player.Release(ctx)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		`{"type":"command","command":"play"}`,
		`{"type":"command","command":"pause"}`,
		`{"type":"command","command":"skip_next"}`,
		`{"type":"command","command":"skip_prev"}`,
		`{"type":"command","command":"set_volume","volume":0}`,
		`{"type":"command","command":"seek","position_ms":5}`,
		`{"type":"command","command":"set_shuffle","enabled":false}`,
		`{"type":"command","command":"set_repeat_track","enabled":false}`,
		`{"type":"command","command":"set_repeat_context","enabled":true}`,
		`{"type":"command","command":"set_repeat_context","enabled":false}`,
		`{"type":"command","command":"set_repeat_track","enabled":true}`,
		`{"type":"command","command":"activate"}`,
		`{"type":"command","command":"pause"}`,
		`{"type":"command","command":"deactivate"}`,
	}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked %q", asked)
	}
}

// The orders of events are those that Soloist 2.1.1 sent when it was chosen in Spotify.
func TestClaimAnswersOnceMusicSounds(t *testing.T) {
	t.Cleanup(func() { quiet = time.Second })
	const (
		away      = `{"type":"auth_state","logged_in":true,"is_active":false,"device_name":"BlueRelief"}`
		active    = `{"type":"device_changed","is_active":true,"device_name":"BlueRelief"}`
		idle      = `{"type":"playback_state","status":"idle","item":{"uri":"","entity_type":"","decorations":{}}}`
		paused    = `{"type":"playback_changed","status":"paused"}`
		buffering = `{"type":"playback_changed","status":"buffering"}`
		playing   = `{"type":"playback_changed","status":"playing"}`
		done      = `{"type":"command_result","command":"play"}`
		refused   = `{"type":"error","message":"nothing to play"}`
		signedOut = `{"type":"error","message":"command requires authentication"}`
	)
	starts := []string{done, buffering, playing}
	for name, test := range map[string]struct {
		greeting, activated []string
		// played is what each play is answered with, in turn.
		played [][]string
		// waits is whether it takes a quiet moment to see that nothing comes by itself.
		waits bool
		want  error
	}{
		"it plays already":                  {greeting: []string{away, active, playing}},
		"a song comes along from a phone":   {greeting: []string{away}, activated: []string{active, buffering, playing}},
		"a paused one is loaded, and asked": {greeting: []string{away}, activated: []string{active, buffering, paused}, played: [][]string{starts}},
		"a paused one is there already":     {greeting: []string{away, paused}, activated: []string{active}, played: [][]string{starts}},
		"it was asked too early": {greeting: []string{away, paused}, activated: []string{active},
			played: [][]string{{done, buffering, paused}, starts}},
		"it did not hear the first time": {greeting: []string{away, paused}, activated: []string{active},
			played: [][]string{{done}, starts}, waits: true},
		"nothing is loaded, but there is a last song": {greeting: []string{away, idle}, activated: []string{active},
			played: [][]string{starts}, waits: true},
		"nothing to go on with, and it says so": {greeting: []string{away, idle}, activated: []string{active},
			played: [][]string{{refused}}, waits: true, want: ErrNothing},
		"nothing to go on with, and it does not say": {greeting: []string{away, idle}, activated: []string{active},
			played: [][]string{{done}, {done}, {done}}, waits: true, want: ErrNothing},
		"signed out": {activated: []string{signedOut}, want: ErrSignedOut},
		"signed out meanwhile": {greeting: []string{away, paused}, activated: []string{active},
			played: [][]string{{signedOut}}, want: ErrSignedOut},
		"it is refused the speaker": {greeting: []string{away}, activated: []string{refused}, want: errors.New("Spotify: nothing to play")},
	} {
		if quiet = time.Minute; test.waits {
			quiet = 50 * time.Millisecond
		}
		plays := 0
		player := speaker(t, test.greeting, func(command string) []string {
			if named(command) == "activate" {
				return test.activated
			}
			plays++
			return test.played[plays-1]
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := player.Claim(ctx)
		cancel()
		if plays != len(test.played) || fmt.Sprint(err) != fmt.Sprint(test.want) {
			t.Errorf("%s: %v after %d plays", name, err, plays)
		}
	}
	if err := at(t, "127.0.0.1:1").Claim(context.Background()); !errors.Is(err, ErrDown) {
		t.Errorf("down: %v", err)
	}
	// A song that never gets there is waited for as long as the caller likes.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	stuck := speaker(t, []string{away}, func(string) []string { return []string{active, buffering} })
	if err := stuck.Claim(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a song that does not load: %v", err)
	}
}

func TestRefusedCommands(t *testing.T) {
	refusing := func(message string) Player {
		return speaker(t, nil, func(string) []string { return []string{`{"type":"error","message":"` + message + `"}`} })
	}
	if err := refusing("command requires authentication").Play(context.Background()); !errors.Is(err, ErrSignedOut) {
		t.Errorf("signed out: %v", err)
	}
	if err := refusing("seek failed").Seek(context.Background(), 5); err == nil || err.Error() != "Spotify: seek failed" {
		t.Errorf("refused: %v", err)
	}
	if err := at(t, "127.0.0.1:1").Play(context.Background()); !errors.Is(err, ErrDown) {
		t.Errorf("down: %v", err)
	}
}
