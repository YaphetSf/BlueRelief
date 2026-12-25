package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bluerelief/internal/accounts"
	"bluerelief/internal/devices"
	"bluerelief/internal/soloist"
	"bluerelief/internal/spotify"
	"bluerelief/internal/state"
)

func init() { hideAfter, revealAgain = 20*time.Millisecond, 20*time.Millisecond }

// spotifyIs is Spotify on the speaker, a minute-long song long since started.
func spotifyIs(playing bool) state.State {
	volume := 72
	return state.State{
		Source: state.Source{Kind: state.Spotify, Active: true, SignedIn: true},
		Playback: state.Playback{IsPlaying: playing, Sounds: playing, PositionMS: 1000,
			PositionUpdatedAt: time.Now().Add(-time.Hour), Speed: 1},
		Track:    &state.Track{ID: "t1", Name: "Song", DurationMS: 60000, Artists: []string{"A"}, Album: "Album", Cover: "https://art"},
		Settings: state.Settings{VolumePercent: &volume, Shuffle: true, Repeat: "context"},
	}
}

// loading is Spotify on the speaker with a song that cannot be heard yet.
func loading() state.State {
	now := spotifyIs(true)
	now.Playback.Sounds, now.Playback.Speed = false, 0
	return now
}

// at is a source that plays at a volume.
func at(volume int, now state.State) state.State {
	now.Settings.VolumePercent = &volume
	return now
}

// signedIn is Spotify that has its account and does nothing, and free one that nobody is signed in to.
var (
	signedIn = state.State{Source: state.Source{Kind: state.Spotify, SignedIn: true}}
	free     = state.State{Source: state.Source{Kind: state.Spotify}}
	gone     = state.State{}
)

type calls struct {
	mu   sync.Mutex
	made []string
}

func (c *calls) add(call string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.made = append(c.made, call)
	return nil
}

func (c *calls) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	made := strings.Join(c.made, "\n")
	c.made = nil
	return made
}

// until waits for these calls and no others, in whatever order.
func (c *calls) until(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	var made []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		made = slices.Sorted(slices.Values(c.made))
		if slices.Equal(made, want) {
			c.made = nil
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
	}
	t.Fatalf("calls = %q, want %q", made, want)
}

// fake is a source that writes down what it is asked and does what it is told on states.
type fake struct {
	*calls
	name   string
	states chan state.State
	taken  chan struct{}
	// claimed is what a claim ends with, and paused what a pause does.
	claimed func(context.Context) error
	paused  func() error
}

func (f *fake) Play(context.Context) error { return f.add(f.name + " play") }
func (f *fake) Pause(context.Context) error {
	f.add(f.name + " pause")
	return f.paused()
}
func (f *fake) Next(context.Context) error     { return f.add(f.name + " next") }
func (f *fake) Previous(context.Context) error { return f.add(f.name + " previous") }
func (f *fake) Volume(_ context.Context, percent int) error {
	return f.add(fmt.Sprint(f.name, " volume ", percent))
}
func (f *fake) Seek(_ context.Context, positionMS int) error {
	return f.add(fmt.Sprint(f.name, " seek ", positionMS))
}
func (f *fake) Shuffle(_ context.Context, on bool) error {
	return f.add(fmt.Sprint(f.name, " shuffle ", on))
}
func (f *fake) Repeat(_ context.Context, mode string) error { return f.add(f.name + " repeat " + mode) }
func (f *fake) Activate(context.Context) error              { return f.add(f.name + " activate") }
func (f *fake) Release(context.Context) error               { return f.add(f.name + " release") }
func (f *fake) Claim(ctx context.Context) error {
	f.add(f.name + " claim")
	return f.claimed(ctx)
}
func (f *fake) Follow(ctx context.Context, report func(state.State)) {
	for {
		select {
		case now := <-f.states:
			report(now)
			f.taken <- struct{}{}
		case <-ctx.Done():
			return
		}
	}
}

// receiver is AirPlay: a source, and not one of the speakers.
type receiver struct{ Source }

type rig struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	calls  *calls
	// network is who was put on the home network, or taken off it. The next few times that fails.
	network *calls
	fails   atomic.Int32
	sources map[string]*fake
	// recent is what Spotify says they last played.
	recent string
	cover  string
}

func write(t *testing.T, path, text string) {
	t.Helper()
	next := path + ".next"
	if err := os.WriteFile(next, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

func registered(name, key, rest string) string {
	sum := sha256.Sum256([]byte(key))
	return "[[device]]\nname = \"" + name + "\"\nsha256 = \"" + hex.EncodeToString(sum[:]) + "\"\n" + rest + "\n"
}

// newRig serves two people with accounts and a Spotify on the speaker each, "ding" and "guest", while nothing plays.
func newRig(t *testing.T) *rig {
	t.Helper()
	folder := t.TempDir()
	made := &calls{}
	r := &rig{t: t, calls: made, network: &calls{}, sources: map[string]*fake{}, cover: filepath.Join(folder, "cover-1.jpg"),
		recent: `{"items": [{"track": {"uri": "spotify:track:1"}}, {"track": {"uri": "spotify:track:2"}}]}`}
	for source, name := range map[string]string{state.AirPlay: "airplay", "ding": "ding's", "guest": "guest's"} {
		r.sources[source] = &fake{calls: made, name: name, states: make(chan state.State), taken: make(chan struct{}),
			claimed: func(context.Context) error { return nil }, paused: func() error { return nil }}
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if request.URL.Path == "/me/player/devices" {
			io.WriteString(w, `{"devices": [{"id": "speaker", "name": "BlueRelief"}]}`)
			return
		}
		made.add(strings.TrimSpace(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ") + " " +
			request.Method + " " + request.URL.Path + " " + string(body)))
		switch request.URL.Path {
		case "/me/playlists":
			io.WriteString(w, `{"items": []}`)
		case "/me/player/recently-played":
			io.WriteString(w, r.recent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(api.Close)

	write(t, filepath.Join(folder, "accounts.json"), `{
		"ding": {"id": "listener", "name": "D", "access_token": "ding-token", "refresh_token": "r", "expires_at": "2099-01-01T00:00:00Z"},
		"guest": {"id": "other", "name": "G", "access_token": "guest-token", "refresh_token": "r", "expires_at": "2099-01-01T00:00:00Z",
			"authorized_at": "2026-12-22T09:00:00Z"}
	}`)
	write(t, filepath.Join(folder, "devices.toml"),
		registered("ding", "owner", "admin = true")+
			registered("guest", "visitor", "admin = false\nservices = [\"music\"]")+
			registered("new", "newcomer", "admin = false\nservices = [\"music\"]")+
			registered("reader", "reader", "admin = false\nservices = [\"read\"]"))
	write(t, r.cover, "\xff\xd8\xff\xe0 jpeg")

	store, err := accounts.Open(filepath.Join(folder, "accounts.json"), "client")
	if err != nil {
		t.Fatal(err)
	}
	r.server = &Server{
		Registry: devices.NewRegistry(filepath.Join(folder, "devices.toml")),
		Accounts: store,
		Speakers: map[string]Speaker{"ding": r.sources["ding"], "guest": r.sources["guest"]},
		Reveal: func(_ context.Context, person string, on bool) error {
			if r.fails.Add(-1) >= 0 {
				return errors.New("sudo wants a password")
			}
			return r.network.add(fmt.Sprint(person, " ", on))
		},
		AirPlay: receiver{r.sources[state.AirPlay]},
		Library: spotify.NewClientAt(api.URL, store, "BlueRelief"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.http = httptest.NewServer(r.server.Handler(ctx))
	r.server.Watch(ctx)
	t.Cleanup(func() { cancel(); r.http.Close() })
	return r
}

// playing is a rig whose speaker one source has: AirPlay, or a person's Spotify.
func playing(t *testing.T, source string) *rig {
	t.Helper()
	r := newRig(t)
	if source == state.AirPlay {
		r.now(source, r.airplay())
	} else {
		r.now(source, spotifyIs(true))
	}
	r.holds(source)
	return r
}

// now is what a source does from here on.
func (r *rig) now(source string, now state.State) {
	r.sources[source].states <- now
	<-r.sources[source].taken
}

// airplay is a song that a phone sends.
func (r *rig) airplay() state.State {
	volume := 50
	return state.State{
		Source:   state.Source{Kind: state.AirPlay, Active: true, Sender: "Phone"},
		Playback: state.Playback{IsPlaying: true, Sounds: true, Speed: 1},
		Track:    &state.Track{ID: "airplay:1", Name: "Cast", Cover: r.cover},
		Settings: state.Settings{VolumePercent: &volume},
	}
}

// quiet is that nobody was asked anything, a moment after the last report.
func (r *rig) quiet() {
	r.t.Helper()
	time.Sleep(50 * time.Millisecond)
	if made := r.calls.take(); made != "" {
		r.t.Errorf("made %q", made)
	}
}

func (r *rig) holds(source string) {
	r.t.Helper()
	r.server.mu.Lock()
	defer r.server.mu.Unlock()
	if r.server.holder != source {
		r.t.Fatalf("%q has the speaker, not %q", r.server.holder, source)
	}
}

func (r *rig) ask(key, method, path, body string) (int, string) {
	r.t.Helper()
	request, _ := http.NewRequest(method, r.http.URL+path, strings.NewReader(body))
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, strings.TrimSpace(string(data))
}

func (r *rig) until(want ...string) {
	r.t.Helper()
	r.calls.until(r.t, want...)
}

// stream is what a phone's event stream says.
func (r *rig) stream(key string) <-chan Player {
	r.t.Helper()
	request, _ := http.NewRequest("GET", r.http.URL+"/v1/events", nil)
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { response.Body.Close() })
	players := make(chan Player, 100)
	go func() {
		defer close(players)
		for lines := bufio.NewScanner(response.Body); lines.Scan(); {
			if data, found := strings.CutPrefix(lines.Text(), "data: "); found {
				var player Player
				if json.Unmarshal([]byte(data), &player) != nil {
					return
				}
				players <- player
			}
		}
	}()
	return players
}

func next(t *testing.T, stream <-chan Player) Player {
	t.Helper()
	select {
	case player, open := <-stream:
		if !open {
			t.Fatal("the stream ended")
		}
		return player
	case <-time.After(5 * time.Second):
		t.Fatal("the stream says nothing")
	}
	return Player{}
}

func silent(t *testing.T, stream <-chan Player, why string) {
	t.Helper()
	select {
	case player := <-stream:
		t.Errorf("%s: the stream says %+v", why, player)
	case <-time.After(3 * settling):
	}
}

func TestEveryPathWantsAKeyWithMusic(t *testing.T) {
	r := playing(t, "ding")
	for _, path := range []string{"/", "/v1/player", "/v1/events", "/v1/artwork", "/v1/account", "/nothing"} {
		if status, body := r.ask("", "GET", path, ""); status != 401 || body != `{"detail":"device key required"}` {
			t.Errorf("%s without a key: %d %s", path, status, body)
		}
		if status, body := r.ask("reader", "GET", path, ""); status != 403 || body != `{"detail":"service not granted"}` {
			t.Errorf("%s without music: %d %s", path, status, body)
		}
	}
	if status, _ := r.ask("owner", "GET", "/nothing", ""); status != 404 {
		t.Errorf("unknown path: %d", status)
	}
}

func TestARegistryThatCannotBeReadLetsNobodyInAndRevokesNobody(t *testing.T) {
	r := playing(t, "ding")
	write(t, filepath.Join(filepath.Dir(r.cover), "devices.toml"), "[[device]\n")
	for _, key := range []string{"", "owner", "stranger"} {
		if status, body := r.ask(key, "GET", "/v1/player", ""); status != 503 || body != `{"detail":"The list of keys cannot be read"}` {
			t.Errorf("%q: %d %s", key, status, body)
		}
	}
}

func TestPlayerShowsTheSource(t *testing.T) {
	r := playing(t, "ding")
	_, body := r.ask("visitor", "GET", "/v1/player", "")
	want := `{"source":"spotify","person":"ding","ready":false,"is_playing":true,"position_ms":60000,"volume":72,"shuffle":true,"repeat":"context",` +
		`"track":{"id":"t1","title":"Song","artists":["A"],"album":"Album","duration_ms":60000,"artwork":"https://art"}}`
	if body != want {
		t.Errorf("spotify: %s", body)
	}

	r.now("ding", state.State{
		Source:   state.Source{Kind: state.Spotify, Active: true, SignedIn: true},
		Playback: state.Playback{IsPlaying: true, Sounds: true, PositionMS: 1000, Speed: 1.5},
		Track:    &state.Track{ID: "e1", Name: "Episode", ShowName: "Show", DurationMS: 3600000},
	})
	_, body = r.ask("visitor", "GET", "/v1/player", "")
	want = `{"source":"spotify","person":"ding","ready":false,"is_playing":true,"position_ms":1000,"speed":1.5,"shuffle":false,"repeat":"off",` +
		`"track":{"id":"e1","title":"Episode","artists":["Show"],"duration_ms":3600000}}`
	if body != want {
		t.Errorf("podcast: %s", body)
	}

	r = playing(t, state.AirPlay)
	_, body = r.ask("visitor", "GET", "/v1/player", "")
	want = `{"source":"airplay","sender":"Phone","ready":false,"is_playing":true,"position_ms":0,"volume":50,"shuffle":false,"repeat":"off",` +
		`"track":{"id":"airplay:1","title":"Cast","artists":[],"artwork":"/v1/artwork?rev=cover-1.jpg"}}`
	if body != want {
		t.Errorf("airplay: %s", body)
	}
	if status, body := r.ask("visitor", "GET", "/v1/artwork?rev=cover-1.jpg", ""); status != 200 || !strings.HasPrefix(body, "\xff\xd8") {
		t.Errorf("artwork: %d %q", status, body)
	}
	r.now(state.AirPlay, gone)
	if status, _ := r.ask("visitor", "GET", "/v1/artwork?rev=cover-1.jpg", ""); status != 404 {
		t.Errorf("artwork of nothing: %d", status)
	}

	r = newRig(t)
	if _, body = r.ask("owner", "GET", "/v1/player", ""); body != `{"ready":false,"is_playing":false,"position_ms":0,"shuffle":false,"repeat":"off"}` {
		t.Errorf("idle: %s", body)
	}
	// Signed in, it stays so while Soloist restarts for an update.
	r.now("ding", at(40, signedIn))
	r.now("ding", gone)
	if _, body = r.ask("owner", "GET", "/v1/player", ""); body != `{"ready":true,"is_playing":false,"position_ms":0,"shuffle":false,"repeat":"off"}` {
		t.Errorf("down: %s", body)
	}
}

func TestControlsReachTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	for path, asked := range map[string][2]string{
		"pause": {"", "pause"}, "next": {"", "next"}, "previous": {"", "previous"}, "play": {"", "play"},
		"volume": {`{"percent": 30}`, "volume 30"}, "seek": {`{"position_ms": 5}`, "seek 5"},
		"shuffle": {`{"on": false}`, "shuffle false"}, "repeat": {`{"mode": "track"}`, "repeat track"},
	} {
		// Whoever asks, with a Spotify account or without one.
		for _, key := range []string{"visitor", "newcomer"} {
			if status, reply := r.ask(key, "POST", "/v1/player/"+path, asked[0]); status != 204 {
				t.Errorf("%s: %d %s", path, status, reply)
			}
			if made := r.calls.take(); made != "ding's "+asked[1] {
				t.Errorf("%s asked %q", path, made)
			}
		}
	}
	if status, _ := r.ask("visitor", "GET", "/v1/library/playlists", ""); status != 200 {
		t.Errorf("playlists: %d", status)
	}
	if made := r.calls.take(); made != "guest-token GET /me/playlists" {
		t.Errorf("playlists asked %q", made)
	}
	if status, body := r.ask("newcomer", "GET", "/v1/library/recent", ""); status != 409 {
		t.Errorf("newcomer's library: %d %s", status, body)
	}
}

func TestWhatSomeonePicksGivesThemTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	// It comes from their own library, as their own account, to their own Spotify.
	const starts = `guest-token PUT /me/player/play {"context_uri":"spotify:playlist:1"}`
	for name, test := range map[string]struct {
		now    state.State
		status int
		answer string
		asked  string
	}{
		"down":           {gone, 502, `{"error":"Spotify is not running on BlueRelief"}`, ""},
		"not chosen yet": {free, 409, `{"error":"Choose BlueRelief in Spotify first"}`, ""},
		"theirs already": {spotifyIs(false), 204, "", starts},
		"the other's":    {signedIn, 204, "", "guest's activate\n" + starts},
	} {
		r.now("guest", test.now)
		status, answer := r.ask("visitor", "POST", "/v1/player/play", `{"context": "spotify:playlist:1"}`)
		if asked := r.calls.take(); status != test.status || answer != test.answer || asked != test.asked {
			t.Errorf("%s: %d %s, asked %q", name, status, answer, asked)
		}
		r.now("guest", gone)
	}
	if status, _ := r.ask("newcomer", "POST", "/v1/player/play", `{"tracks": ["spotify:track:1"]}`); status != 409 || r.calls.take() != "" {
		t.Errorf("someone with no Spotify here: %d", status)
	}
}

func TestAirPlayTakesTransportAndVolumeOnly(t *testing.T) {
	r := playing(t, state.AirPlay)
	for path, asked := range map[string][2]string{
		"play": {"", "play"}, "pause": {"", "pause"}, "next": {"", "next"}, "previous": {"", "previous"},
		"volume": {`{"percent": 30}`, "volume 30"},
	} {
		if status, _ := r.ask("newcomer", "POST", "/v1/player/"+path, asked[0]); status != 204 {
			t.Errorf("%s: %d", path, status)
		}
		if made := r.calls.take(); made != "airplay "+asked[1] {
			t.Errorf("%s asked %q", path, made)
		}
	}
	for path, body := range map[string]string{"seek": `{"position_ms": 5}`, "shuffle": `{"on": true}`, "repeat": `{"mode": "off"}`} {
		if status, _ := r.ask("owner", "POST", "/v1/player/"+path, body); status != 409 || r.calls.take() != "" {
			t.Errorf("%s: %d", path, status)
		}
	}
}

func TestBadRequests(t *testing.T) {
	r := playing(t, "ding")
	for path, bodies := range map[string][]string{
		"volume":  {"", "{}", `{"percent": 101}`, `{"percent": -1}`, "nonsense"},
		"seek":    {"", `{"position_ms": -1}`},
		"shuffle": {"", `{"on": "yes"}`},
		"repeat":  {"", `{"mode": "all"}`},
	} {
		for _, body := range bodies {
			if status, _ := r.ask("owner", "POST", "/v1/player/"+path, body); status != 400 || r.calls.take() != "" {
				t.Errorf("%s %q: %d", path, body, status)
			}
		}
	}
	if status, _ := r.ask("owner", "POST", "/v1/account", `{"code": "c", "state": "s"}`); status != 400 {
		t.Errorf("an unknown sign-in: %d", status)
	}
	if status, _ := r.ask("owner", "GET", "/v1/player/pause", ""); status == 204 {
		t.Error("a GET paused")
	}
}

func TestTheSourceThatStartsHasTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	r.now(state.AirPlay, r.airplay())
	r.until("ding's pause")
	r.holds(state.AirPlay)
	// Spotify paused, or picked again without playing, leaves AirPlay alone.
	r.now("ding", spotifyIs(false))
	r.now("ding", gone)
	r.now("ding", spotifyIs(false))
	r.quiet()
	r.holds(state.AirPlay)
	r.now("ding", spotifyIs(true))
	r.until("airplay pause")
	r.holds("ding")
	r.now(state.AirPlay, gone)
	r.now("ding", spotifyIs(true))
	r.quiet()
	r.now("ding", gone)
	r.holds("")
}

func TestTheSourceThatStaysGetsTheSpeakerBack(t *testing.T) {
	r := playing(t, state.AirPlay)
	r.now("ding", spotifyIs(false))
	r.now(state.AirPlay, gone)
	r.holds("ding")
}

func TestASongThatIsOnlyLoadedSilencesNobody(t *testing.T) {
	r := playing(t, "ding")
	// What Soloist does when BlueRelief is picked in Spotify with a paused song.
	r.now("guest", signedIn)
	r.now("guest", loading())
	r.now("guest", spotifyIs(false))
	r.quiet()
	r.holds("ding")
	r.now("guest", loading())
	r.now("guest", spotifyIs(true))
	r.until("ding's pause")
	r.holds("guest")
}

func TestTwoPeopleShareTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	// The one who starts has it, and the other stops.
	r.now("guest", spotifyIs(true))
	r.until("ding's pause")
	r.holds("guest")
	r.now("ding", spotifyIs(false))
	if _, body := r.ask("owner", "GET", "/v1/player", ""); !strings.Contains(body, `"person":"guest","ready":true,"is_playing":true`) {
		t.Errorf("ding sees %s", body)
	}
	r.ask("owner", "POST", "/v1/player/next", "")
	r.until("guest's next")
	// What the other left paused is not in anyone's way.
	r.now("guest", spotifyIs(false))
	for key, person := range map[string]string{"owner": "ding", "visitor": "guest"} {
		if _, body := r.ask(key, "GET", "/v1/player", ""); !strings.Contains(body, `"person":"`+person+`"`) {
			t.Errorf("%s sees %s", key, body)
		}
		r.ask(key, "POST", "/v1/player/play", "")
		r.until(person + "'s play")
	}
	// Somebody with no Spotify on the speaker has only what plays.
	if _, body := r.ask("newcomer", "GET", "/v1/player", ""); strings.Contains(body, "source") {
		t.Errorf("newcomer sees %s", body)
	}
	if status, _ := r.ask("newcomer", "POST", "/v1/player/play", ""); status != 409 {
		t.Errorf("newcomer's play: %d", status)
	}
}

// pausedByTheVisitor is a rig whose speaker had ding's music until the visitor paused it, and their phone's stream
// from then on. A song of their own is there too, and paused.
func pausedByTheVisitor(t *testing.T) (*rig, <-chan Player) {
	t.Helper()
	r := playing(t, "ding")
	r.now("guest", spotifyIs(false))
	stream := r.stream("visitor")
	next(t, stream)
	r.visitorPauses()
	if player := next(t, stream); player.Person != "ding" || player.IsPlaying || player.Track == nil {
		t.Fatalf("what they paused = %+v", player)
	}
	return r, stream
}

func (r *rig) visitorPauses() {
	r.t.Helper()
	if status, answer := r.ask("visitor", "POST", "/v1/player/pause", ""); status != 204 {
		r.t.Fatalf("pause: %d %s", status, answer)
	}
	r.until("ding's pause")
	r.now("ding", spotifyIs(false))
}

func TestWhoeverPausesSomeoneElsesMusicCanHaveItGoOn(t *testing.T) {
	r, stream := pausedByTheVisitor(t)
	// It is in nobody else's way.
	if _, body := r.ask("newcomer", "GET", "/v1/player", ""); strings.Contains(body, "source") {
		t.Errorf("newcomer sees %s", body)
	}
	for _, asked := range [][3]string{
		{"seek", `{"position_ms": 5}`, "seek 5"}, {"volume", `{"percent": 30}`, "volume 30"}, {"next", "", "next"},
		{"pause", "", "pause"}, {"play", "", "play"},
	} {
		if status, answer := r.ask("visitor", "POST", "/v1/player/"+asked[0], asked[1]); status != 204 {
			t.Errorf("%s: %d %s", asked[0], status, answer)
		}
		r.until("ding's " + asked[2])
	}
	r.now("ding", spotifyIs(true))
	if player := next(t, stream); player.Person != "ding" || !player.IsPlaying {
		t.Errorf("played on = %+v", player)
	}
	// Once it plays again there is nothing left to undo, and what ding pauses is ding's.
	r.ask("owner", "POST", "/v1/player/pause", "")
	r.now("ding", spotifyIs(false))
	if player := next(t, stream); player.Person != "guest" {
		t.Errorf("paused by ding = %+v", player)
	}
}

func TestWhatTheyPausedStaysWhileSpotifyHasYetToAnswer(t *testing.T) {
	r := playing(t, "ding")
	r.now("guest", spotifyIs(false))
	stream := r.stream("visitor")
	next(t, stream)
	answer, answered := make(chan struct{}), make(chan struct{})
	r.sources["ding"].paused = func() error { <-answer; return nil }
	go func() {
		r.ask("visitor", "POST", "/v1/player/pause", "")
		close(answered)
	}()
	r.until("ding's pause")
	r.now("ding", spotifyIs(false))
	if player := next(t, stream); player.Person != "ding" || player.IsPlaying {
		t.Errorf("before the answer = %+v", player)
	}
	close(answer)
	<-answered
	silent(t, stream, "the answer")
}

func TestWhatTheyPausedStaysUntilSomethingElseHappens(t *testing.T) {
	for name, test := range map[string]struct {
		happens func(r *rig)
		source  string
		person  string
	}{
		"their own starts":      {func(r *rig) { r.now("guest", spotifyIs(true)) }, state.Spotify, "guest"},
		"AirPlay starts":        {func(r *rig) { r.now(state.AirPlay, r.airplay()) }, state.AirPlay, ""},
		"it leaves the speaker": {func(r *rig) { r.now("ding", signedIn) }, state.Spotify, "guest"},
	} {
		r, stream := pausedByTheVisitor(t)
		test.happens(r)
		if player := next(t, stream); player.Source != test.source || player.Person != test.person {
			t.Errorf("%s: %+v", name, player)
		}
		// Back on the speaker, and paused, it is not before them again.
		r.now("guest", signedIn)
		r.now(state.AirPlay, gone)
		r.now("ding", spotifyIs(false))
		r.holds("ding")
		if _, body := r.ask("visitor", "GET", "/v1/player", ""); strings.Contains(body, "source") {
			t.Errorf("%s: later they see %s", name, body)
		}
	}
}

func TestWhatTheyPausedLeavesTheirPageByItself(t *testing.T) {
	was := undoFor
	t.Cleanup(func() { undoFor = was })
	undoFor = 500 * time.Millisecond
	r, stream := pausedByTheVisitor(t)
	if player := next(t, stream); player.Person != "guest" {
		t.Errorf("after a while = %+v", player)
	}

	// The time of one pause is not that of the next.
	r, stream = pausedByTheVisitor(t)
	undoFor = time.Hour
	r.now("ding", spotifyIs(true))
	next(t, stream)
	r.visitorPauses()
	next(t, stream)
	time.Sleep(500 * time.Millisecond)
	silent(t, stream, "the first pause is over")
}

func TestAPauseThatFailedKeepsNothing(t *testing.T) {
	r := playing(t, "ding")
	r.sources["ding"].paused = func() error { return errors.New("Spotify did not answer pause") }
	if status, _ := r.ask("visitor", "POST", "/v1/player/pause", ""); status != 502 {
		t.Errorf("pause: %d", status)
	}
	r.now("ding", spotifyIs(false))
	if _, body := r.ask("visitor", "GET", "/v1/player", ""); strings.Contains(body, "source") {
		t.Errorf("they see %s", body)
	}
}

func TestTheSpeakerKeepsItsLevel(t *testing.T) {
	r := newRig(t)
	// What is on when the server starts has the right one, whoever tells it first.
	r.now("guest", at(72, spotifyIs(false)))
	r.now("ding", at(22, spotifyIs(true)))
	r.now("guest", gone)
	r.quiet()
	r.now("guest", at(72, spotifyIs(true)))
	r.until("ding's pause", "guest's volume 22")
	r.now("guest", at(22, spotifyIs(true)))
	r.now("ding", at(22, spotifyIs(false)))

	// Their phone may tell the volume it remembers after the music started.
	r.now("guest", at(100, spotifyIs(true)))
	r.until("guest's volume 22")
	r.now("guest", at(22, spotifyIs(true)))
	// Later it is they who turn it, in Spotify, and it stays so when they pause and go on.
	r.server.mu.Lock()
	r.server.since = r.server.since.Add(-ownLevelAfter)
	r.server.mu.Unlock()
	r.now("guest", at(35, spotifyIs(true)))
	r.now("guest", at(35, spotifyIs(false)))
	r.now("guest", at(35, spotifyIs(true)))
	r.quiet()
	r.now("guest", at(35, spotifyIs(false)))
	// The other goes on at that, not at what they had, and sees it before.
	if _, body := r.ask("owner", "GET", "/v1/player", ""); !strings.Contains(body, `"volume":35`) {
		t.Errorf("ding sees %s", body)
	}
	r.now("ding", at(22, loading()))
	r.now("ding", at(22, spotifyIs(true)))
	r.until("ding's volume 35")
	r.now("ding", at(35, spotifyIs(true)))

	// Turned in the app it is for whoever comes next, whose phone tells its own before the music.
	r.ask("owner", "POST", "/v1/player/volume", `{"percent": 60}`)
	r.until("ding's volume 60")
	r.now("ding", at(60, spotifyIs(true)))
	r.now("guest", at(35, signedIn))
	r.now("guest", at(35, spotifyIs(false)))
	r.until("guest's volume 60")
	r.now("guest", at(100, spotifyIs(false)))
	r.until("guest's volume 60")
	r.now("guest", at(60, spotifyIs(true)))
	r.until("ding's pause")
	r.now("ding", at(60, spotifyIs(false)))
	// AirPlay has a scale of its own.
	r.now(state.AirPlay, r.airplay())
	r.until("guest's pause")
}

func TestClaimingTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	claim := func(key string, status int, answer string) {
		t.Helper()
		if got, body := r.ask(key, "POST", "/v1/speaker", ""); got != status || body != answer {
			t.Errorf("claim: %d %s", got, body)
		}
	}
	claim("newcomer", 409, `{"error":"BlueRelief has no Spotify for you"}`)
	claim("visitor", 502, `{"error":"Spotify is not running on BlueRelief"}`)
	// Not signed in on the speaker: they choose it in Spotify.
	r.now("guest", free)
	claim("visitor", 200, `{"choose":true}`)
	r.quiet()
	// Signed in, the other plays on until theirs sounds.
	r.now("guest", signedIn)
	r.sources["guest"].claimed = func(context.Context) error {
		r.now("guest", loading())
		time.Sleep(20 * time.Millisecond)
		if made := r.calls.take(); made != "guest's claim" {
			t.Errorf("before it sounds: %q", made)
		}
		r.now("guest", spotifyIs(true))
		return nil
	}
	claim("visitor", 200, `{"choose":false}`)
	r.until("ding's pause")
	r.holds("guest")
}

func TestReleasingTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	release := func(key string, status int, answer string) {
		t.Helper()
		if got, body := r.ask(key, "DELETE", "/v1/speaker", ""); got != status || body != answer {
			t.Errorf("release: %d %s", got, body)
		}
	}
	release("newcomer", 409, `{"error":"BlueRelief has no Spotify for you"}`)
	// Nobody lets go of somebody else's.
	r.now("guest", signedIn)
	release("visitor", 204, "")
	r.quiet()
	r.holds("ding")

	release("owner", 204, "")
	r.until("ding's release")
	r.now("ding", signedIn)
	r.holds("")
	if _, body := r.ask("owner", "GET", "/v1/player", ""); strings.Contains(body, "source") || !strings.Contains(body, `"ready":true`) {
		t.Errorf("after it: %s", body)
	}
	// There is nothing to let go of twice.
	release("owner", 204, "")
	r.quiet()
}

func TestAClaimGoesOnWithoutThePhone(t *testing.T) {
	r := newRig(t)
	r.now("ding", signedIn)
	asked, lock := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	r.sources["ding"].claimed = func(ctx context.Context) error {
		lock()
		time.Sleep(50 * time.Millisecond)
		ended <- ctx.Err()
		return nil
	}
	request, _ := http.NewRequestWithContext(asked, "POST", r.http.URL+"/v1/speaker", nil)
	request.Header.Set("Authorization", "Bearer owner")
	if _, err := http.DefaultClient.Do(request); err == nil {
		t.Error("the phone was there to the end")
	}
	if err := <-ended; err != nil {
		t.Errorf("the claim ended with the phone: %v", err)
	}
}

func TestAClaimWithNothingToResumePlaysTheRecentSongs(t *testing.T) {
	r := newRig(t)
	r.now("guest", signedIn)
	r.sources["guest"].claimed = func(context.Context) error { return soloist.ErrNothing }
	answered := make(chan string, 1)
	claim := func() {
		status, body := r.ask("visitor", "POST", "/v1/speaker", "")
		answered <- fmt.Sprint(status, " ", body)
	}
	const recent = "guest-token GET /me/player/recently-played"
	go claim()
	r.until("guest's claim", recent, `guest-token PUT /me/player/play {"uris":["spotify:track:1","spotify:track:2"]}`)
	r.now("guest", loading())
	select {
	case answer := <-answered:
		t.Errorf("before it sounds: %s", answer)
	case <-time.After(50 * time.Millisecond):
	}
	r.now("guest", spotifyIs(true))
	if answer := <-answered; answer != `200 {"choose":false}` {
		t.Errorf("claim: %s", answer)
	}

	r.recent = `{"items": []}`
	claim()
	if answer := <-answered; answer != `409 {"error":"Nothing to play"}` {
		t.Errorf("no recent songs: %s", answer)
	}
	r.until("guest's claim", recent)
	r.server.Accounts.Remove("guest")
	claim()
	if answer := <-answered; answer != `409 {"error":"Connect Spotify in Settings first"}` {
		t.Errorf("no account: %s", answer)
	}
}

func TestASpotifyNobodyIsSignedInToIsOnTheNetwork(t *testing.T) {
	r := newRig(t)
	r.now("guest", free)
	r.network.until(t, "guest true")
	// However long it takes, and whatever they ask for meanwhile.
	r.ask("visitor", "POST", "/v1/speaker", "")
	r.now("guest", free)
	r.now("guest", signedIn)
	r.network.until(t, "guest false")
	// A Soloist that restarts is still signed in, and one that lost its sign-in is free again.
	r.now("guest", gone)
	r.now("guest", signedIn)
	r.now("guest", free)
	r.network.until(t, "guest true")
	r.now("ding", signedIn)
	r.network.until(t, "ding false")
	// One that could not be shown is tried until it is.
	r.fails.Store(3)
	r.now("ding", free)
	r.network.until(t, "ding true")
}

func TestEventsFollowTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	stream := r.stream("visitor")
	if first := next(t, stream); first.Source != state.Spotify {
		t.Fatalf("first = %+v", first)
	}
	r.now(state.AirPlay, r.airplay())
	if player := next(t, stream); player.Source != state.AirPlay {
		t.Fatalf("then = %+v", player)
	}
}

func TestEventsAreSentWhenThePictureChanges(t *testing.T) {
	r := newRig(t)
	song := func(title string, positionMS int) state.State {
		now := spotifyIs(true)
		now.Track.Name, now.Playback.PositionMS, now.Playback.PositionUpdatedAt = title, positionMS, time.Now()
		return now
	}
	r.now("ding", song("Song", 1000))
	stream := r.stream("owner")
	next(t, stream)
	for i := range 10 {
		r.now("ding", song(fmt.Sprint("Song ", i), 0))
	}
	frames := 1
	for ; next(t, stream).Track.Title != "Song 9"; frames++ {
	}
	if frames > 2 {
		t.Errorf("a song that starts is %d events", frames)
	}
	started := time.Now()
	r.now("ding", song("Song 9", int(time.Since(started).Milliseconds())))
	silent(t, stream, "the position ran on")
	r.now("guest", signedIn)
	silent(t, stream, "the other plays on their phone")
	r.now("ding", song("Song 9", 30000))
	if player := next(t, stream); player.PositionMS < 30000 {
		t.Errorf("a seek = %+v", player)
	}
}

func TestAccounts(t *testing.T) {
	r := playing(t, "ding")
	if _, body := r.ask("visitor", "GET", "/v1/account", ""); body != `{"account":{"id":"other","name":"G","until":"2027-06-20"}}` {
		t.Errorf("account: %s", body)
	}
	if _, body := r.ask("owner", "GET", "/v1/account", ""); body != `{"account":{"id":"listener","name":"D"}}` {
		t.Errorf("an account from before the day was kept: %s", body)
	}
	if _, body := r.ask("newcomer", "GET", "/v1/account", ""); body != `{"account":null}` {
		t.Errorf("no account: %s", body)
	}
	if status, body := r.ask("newcomer", "POST", "/v1/account/login", ""); status != 200 || !strings.Contains(body, `"url":"https://accounts.spotify.com/authorize?`) {
		t.Errorf("login: %d %s", status, body)
	}
	if status, body := r.ask("newcomer", "POST", "/v1/account/token", ""); status != 409 || strings.Contains(body, "access_token") {
		t.Errorf("token without an account: %d %s", status, body)
	}
	if status, body := r.ask("visitor", "POST", "/v1/account/token", ""); status != 200 || body != `{"access_token":"guest-token"}` {
		t.Errorf("token: %d %s", status, body)
	}
	if status, body := r.ask("visitor", "DELETE", "/v1/account", ""); status != 200 || body != `{"account":null}` {
		t.Errorf("remove: %d %s", status, body)
	}
	if _, connected := r.server.Accounts.Of("guest"); connected {
		t.Error("the account stayed")
	}
}
