package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bluerelief/internal/accounts"
	"bluerelief/internal/devices"
	"bluerelief/internal/spotify"
	"bluerelief/internal/state"
)

const airplay = `{
	"source": {"kind": "airplay", "active": true},
	"playback": {"is_playing": true},
	"track": {"id": "airplay:1", "name": "Cast", "covers": ["/v1/artwork?rev=1"]},
	"settings": {"volume_percent": 50}
}`

const airplayGone = `{"source": {"kind": "idle", "active": false}}`

// spotifyIs is Spotify on the speaker, a minute-long song long since started.
func spotifyIs(playing bool) state.State {
	position, duration, volume, shuffle, repeat := 1000, 60000, 72, true, "context"
	return state.State{
		Source:   state.Source{Kind: state.Spotify, Active: true, SignedIn: true},
		Playback: state.Playback{IsPlaying: playing, PositionMS: &position, PositionUpdatedAt: time.Now().Add(-time.Hour)},
		Track:    &state.Track{ID: "t1", Name: "Song", DurationMS: &duration, Artists: []string{"A"}, Album: "Album", Covers: []string{"https://art"}},
		Settings: state.Settings{VolumePercent: &volume, Shuffle: &shuffle, Repeat: &repeat},
	}
}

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

func (c *calls) until(t *testing.T, want string) {
	t.Helper()
	var made string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if made += c.take(); made == want {
			return
		}
	}
	t.Fatalf("calls = %q, want %q", made, want)
}

type fakeAirPlay struct{ *calls }

func (f fakeAirPlay) Play(context.Context) error     { return f.add("airplay play") }
func (f fakeAirPlay) Pause(context.Context) error    { return f.add("airplay pause") }
func (f fakeAirPlay) Next(context.Context) error     { return f.add("airplay next") }
func (f fakeAirPlay) Previous(context.Context) error { return f.add("airplay previous") }
func (f fakeAirPlay) Volume(_ context.Context, percent int) error {
	return f.add("airplay volume")
}

type fakeSpeaker struct {
	*calls
	name   string
	states chan state.State
}

func (f fakeSpeaker) Play(context.Context) error     { return f.add(f.name + " play") }
func (f fakeSpeaker) Pause(context.Context) error    { return f.add(f.name + " pause") }
func (f fakeSpeaker) Next(context.Context) error     { return f.add(f.name + " next") }
func (f fakeSpeaker) Previous(context.Context) error { return f.add(f.name + " previous") }
func (f fakeSpeaker) Volume(_ context.Context, percent int) error {
	return f.add(fmt.Sprint(f.name, " volume ", percent))
}
func (f fakeSpeaker) Seek(_ context.Context, positionMS int) error {
	return f.add(fmt.Sprint(f.name, " seek ", positionMS))
}
func (f fakeSpeaker) Shuffle(_ context.Context, on bool) error {
	return f.add(fmt.Sprint(f.name, " shuffle ", on))
}
func (f fakeSpeaker) Repeat(_ context.Context, mode string) error {
	return f.add(f.name + " repeat " + mode)
}
func (f fakeSpeaker) Claim(context.Context) error { return f.add(f.name + " claim") }
func (f fakeSpeaker) Follow(ctx context.Context, report func(state.State)) {
	for {
		select {
		case now := <-f.states:
			report(now)
		case <-ctx.Done():
			return
		}
	}
}

type rig struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	calls  *calls
	// network is who was put on the home network, or taken off it.
	network *calls
	states  map[string]chan state.State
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
	made, network := &calls{}, &calls{}
	states := map[string]chan state.State{"ding": make(chan state.State), "guest": make(chan state.State)}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/me/player/devices" {
			io.WriteString(w, `{"devices": [{"id": "speaker", "name": "BlueRelief"}]}`)
			return
		}
		made.add(strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") + " " +
			r.Method + " " + r.URL.Path + " " + string(body)))
		if strings.HasPrefix(r.URL.Path, "/me/playlists") {
			io.WriteString(w, `{"items": []}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(api.Close)

	write(t, filepath.Join(folder, "accounts.json"), `{
		"ding": {"id": "listener", "name": "D", "access_token": "ding-token", "refresh_token": "r", "expires_at": "2099-01-01T00:00:00Z"},
		"guest": {"id": "other", "name": "G", "access_token": "guest-token", "refresh_token": "r", "expires_at": "2099-01-01T00:00:00Z"}
	}`)
	write(t, filepath.Join(folder, "devices.toml"),
		registered("ding", "owner", "admin = true")+
			registered("guest", "visitor", "admin = false\nservices = [\"music\"]")+
			registered("new", "newcomer", "admin = false\nservices = [\"music\"]")+
			registered("reader", "reader", "admin = false\nservices = [\"read\"]"))
	write(t, filepath.Join(folder, "artwork"), "\xff\xd8\xff\xe0 jpeg")

	store, err := accounts.Open(filepath.Join(folder, "accounts.json"), "client")
	if err != nil {
		t.Fatal(err)
	}
	music := &Server{
		Registry: devices.NewRegistry(filepath.Join(folder, "devices.toml")),
		Accounts: store,
		Speakers: map[string]Speaker{
			"ding":  fakeSpeaker{made, "ding's", states["ding"]},
			"guest": fakeSpeaker{made, "guest's", states["guest"]},
		},
		Reveal: func(_ context.Context, person string, on bool) error {
			return network.add(fmt.Sprint(person, " ", on))
		},
		AirPlay:     fakeAirPlay{made},
		Library:     spotify.NewClientAt(api.URL, store, "BlueRelief"),
		AirPlayPath: filepath.Join(folder, "airplay.json"),
		ArtworkPath: filepath.Join(folder, "artwork"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := httptest.NewServer(music.Handler(ctx))
	go music.Watch(ctx)
	t.Cleanup(func() { cancel(); served.Close() })
	return &rig{t, music, served, made, network, states}
}

// playing is a rig whose speaker one source has: AirPlay, or a person's Spotify.
func playing(t *testing.T, source string) *rig {
	t.Helper()
	r := newRig(t)
	if source != state.AirPlay {
		r.states[source] <- spotifyIs(true)
	} else {
		r.airplay(airplay)
	}
	r.holds(source)
	return r
}

func (r *rig) spotify(now state.State) { r.states["ding"] <- now }
func (r *rig) airplay(text string)     { write(r.t, r.server.AirPlayPath, text) }

func (r *rig) holding() string {
	r.server.mu.Lock()
	defer r.server.mu.Unlock()
	return r.server.holder
}

func (r *rig) holds(source string) {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if r.holding() == source {
			return
		}
	}
	r.t.Fatalf("%q has the speaker, not %q", r.holding(), source)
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

func (r *rig) until(want string) {
	r.t.Helper()
	r.calls.until(r.t, want)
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

func TestPlayerShowsTheSource(t *testing.T) {
	r := playing(t, "ding")
	_, body := r.ask("visitor", "GET", "/v1/player", "")
	want := `{"source":"spotify","person":"ding","ready":false,"is_playing":true,"position_ms":60000,"volume":72,"shuffle":true,"repeat":"context",` +
		`"track":{"id":"t1","title":"Song","artists":["A"],"album":"Album","duration_ms":60000,"artwork":"https://art"}}`
	if body != want {
		t.Errorf("spotify: %s", body)
	}

	r = playing(t, state.AirPlay)
	_, body = r.ask("visitor", "GET", "/v1/player", "")
	want = `{"source":"airplay","ready":false,"is_playing":true,"position_ms":0,"volume":50,"shuffle":false,"repeat":"off",` +
		`"track":{"id":"airplay:1","title":"Cast","artists":[],"artwork":"/v1/artwork?rev=1"}}`
	if body != want {
		t.Errorf("airplay: %s", body)
	}
	if status, body := r.ask("visitor", "GET", "/v1/artwork?rev=1", ""); status != 200 || !strings.HasPrefix(body, "\xff\xd8") {
		t.Errorf("artwork: %d %q", status, body)
	}

	r = newRig(t)
	if _, body = r.ask("owner", "GET", "/v1/player", ""); body != `{"ready":false,"is_playing":false,"position_ms":0,"shuffle":false,"repeat":"off"}` {
		t.Errorf("idle: %s", body)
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
	// What someone picks comes from their own library, as their own account.
	r.ask("visitor", "POST", "/v1/player/play", `{"context": "spotify:playlist:1"}`)
	if made := r.calls.take(); made != `guest-token PUT /me/player/play {"context_uri":"spotify:playlist:1"}` {
		t.Errorf("playlist asked %q", made)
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

func TestAirPlayTakesTransportAndVolumeOnly(t *testing.T) {
	r := playing(t, state.AirPlay)
	for path, body := range map[string]string{"play": "", "pause": "", "next": "", "previous": "", "volume": `{"percent": 30}`} {
		if status, _ := r.ask("newcomer", "POST", "/v1/player/"+path, body); status != 204 {
			t.Errorf("%s: %d", path, status)
		}
		if made := r.calls.take(); made != "airplay "+path {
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
	r.airplay(airplay)
	r.until("ding's pause")
	r.holds(state.AirPlay)
	// Spotify paused, or picked again without playing, leaves AirPlay alone.
	r.spotify(spotifyIs(false))
	r.spotify(state.State{})
	r.spotify(spotifyIs(false))
	r.holds(state.AirPlay)
	r.spotify(spotifyIs(true))
	r.until("airplay pause")
	r.holds("ding")
	r.airplay(airplayGone)
	r.spotify(spotifyIs(true))
	time.Sleep(3 * pollInterval)
	if made := r.calls.take(); made != "" {
		t.Errorf("made %q", made)
	}
	r.spotify(state.State{})
	r.holds("")
}

func TestTheSourceThatStaysGetsTheSpeakerBack(t *testing.T) {
	r := playing(t, state.AirPlay)
	r.spotify(spotifyIs(false))
	r.airplay(airplayGone)
	r.holds("ding")
}

func TestTwoPeopleShareTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	// The one who starts has it, and the other stops.
	r.states["guest"] <- spotifyIs(true)
	r.until("ding's pause")
	r.holds("guest")
	r.spotify(spotifyIs(false))
	if _, body := r.ask("owner", "GET", "/v1/player", ""); !strings.Contains(body, `"person":"guest","ready":true,"is_playing":true`) {
		t.Errorf("ding sees %s", body)
	}
	r.ask("owner", "POST", "/v1/player/next", "")
	r.until("guest's next")
	// What the other left paused is not in anyone's way.
	r.states["guest"] <- spotifyIs(false)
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

func TestClaimingTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	if status, body := r.ask("owner", "POST", "/v1/speaker", ""); status != 200 || body != `{"choose":false}` {
		t.Errorf("claim: %d %s", status, body)
	}
	r.until("ding's claim")
	// Not signed in on the speaker: they choose it in Spotify.
	if status, body := r.ask("visitor", "POST", "/v1/speaker", ""); status != 200 || body != `{"choose":true}` {
		t.Errorf("first claim: %d %s", status, body)
	}
	if made := r.calls.take(); made != "" {
		t.Errorf("first claim made %q", made)
	}
	if status, _ := r.ask("newcomer", "POST", "/v1/speaker", ""); status != 409 {
		t.Errorf("newcomer's claim: %d", status)
	}
}

func TestASpotifyNobodyIsSignedInToIsOnTheNetwork(t *testing.T) {
	r := newRig(t)
	free := state.State{Source: state.Source{Kind: state.Spotify}}
	signedIn := state.State{Source: state.Source{Kind: state.Spotify, SignedIn: true}}
	r.states["guest"] <- free
	r.network.until(t, "guest true")
	// However long it takes, and whatever they ask for meanwhile.
	r.ask("visitor", "POST", "/v1/speaker", "")
	r.states["guest"] <- free
	r.states["guest"] <- signedIn
	r.network.until(t, "guest false")
	// A Soloist that restarts is still signed in, and one that lost its sign-in is free again.
	r.states["guest"] <- state.State{}
	r.states["guest"] <- signedIn
	r.states["guest"] <- free
	r.network.until(t, "guest true")
	r.spotify(signedIn)
	r.network.until(t, "ding false")
}

func TestEventsFollowTheSpeaker(t *testing.T) {
	r := playing(t, "ding")
	request, _ := http.NewRequest("GET", r.http.URL+"/v1/events", nil)
	request.Header.Set("Authorization", "Bearer visitor")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	lines := bufio.NewScanner(response.Body)
	next := func() Player {
		t.Helper()
		for lines.Scan() {
			if data, found := strings.CutPrefix(lines.Text(), "data: "); found {
				var player Player
				if err := json.Unmarshal([]byte(data), &player); err != nil {
					t.Fatal(err)
				}
				return player
			}
		}
		t.Fatal("the stream ended")
		return Player{}
	}
	if first := next(); first.Source != state.Spotify {
		t.Fatalf("first = %+v", first)
	}
	r.airplay(airplay)
	for {
		if player := next(); player.Source == state.AirPlay {
			break
		}
	}
}

func TestAccounts(t *testing.T) {
	r := playing(t, "ding")
	if _, body := r.ask("visitor", "GET", "/v1/account", ""); body != `{"account":{"id":"other","name":"G"}}` {
		t.Errorf("account: %s", body)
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
