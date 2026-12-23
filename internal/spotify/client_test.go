package spotify

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

type tokens struct{ refused []string }

func (t *tokens) AccessToken(_ context.Context, device, refused string) (string, error) {
	t.refused = append(t.refused, refused)
	if refused != "" {
		return "fresh", nil
	}
	return "token-" + device, nil
}

func client(t *testing.T, answer http.HandlerFunc) (*Client, *tokens) {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	held := &tokens{}
	return NewClientAt(server.URL, held, "BlueRelief"), held
}

func TestPlayNamesTheSpeaker(t *testing.T) {
	var asked []string
	speaker := "old"
	client, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = append(asked, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		if r.URL.Path == "/me/player/devices" {
			io.WriteString(w, `{"devices": [{"id": "phone", "name": "iPhone"}, {"id": "`+speaker+`", "name": "BlueRelief"}]}`)
			return
		}
		if r.URL.Query().Get("device_id") != speaker {
			w.WriteHeader(404)
			io.WriteString(w, `{"error": {"status": 404, "message": "Device not found"}}`)
			return
		}
		w.WriteHeader(204)
	})
	ctx := context.Background()
	if err := client.Play(ctx, "ding", "spotify:playlist:1", nil); err != nil {
		t.Fatal(err)
	}
	speaker = "new"
	if err := client.Play(ctx, "ding", "", []string{"spotify:track:1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET /me/player/devices ",
		`PUT /me/player/play?device_id=old {"context_uri":"spotify:playlist:1"}`,
		`PUT /me/player/play?device_id=old {"uris":["spotify:track:1"]}`,
		"GET /me/player/devices ",
		`PUT /me/player/play?device_id=new {"uris":["spotify:track:1"]}`,
	}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked %q", asked)
	}
}

func TestAnAccountWithoutTheSpeakerIsToldSo(t *testing.T) {
	client, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"devices": [{"id": "phone", "name": "iPhone"}]}`)
	})
	if err := client.Play(context.Background(), "guest", "spotify:playlist:1", nil); !errors.Is(err, ErrNoSpeaker) {
		t.Fatalf("err = %v", err)
	}
}

func TestARefusedTokenIsRefreshedOnceAndReasonsPassThrough(t *testing.T) {
	client, held := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(403)
		io.WriteString(w, `{"error": {"status": 403, "message": "Player command failed: Premium required"}}`)
	})
	_, err := client.Recent(context.Background(), "ding")
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != 403 || refusal.Message != "Premium required" {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(held.refused, []string{"", "token-ding"}) {
		t.Fatalf("refused = %q", held.refused)
	}
}

func TestLibraryLists(t *testing.T) {
	client, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/me/playlists?limit=50&offset=0":
			io.WriteString(w, `{"next": "more", "items": [null, {"uri": "p1", "name": "One", "images": null, "items": {"total": 3}}]}`)
		case "/me/playlists?limit=50&offset=50":
			io.WriteString(w, `{"next": null, "items": [{"uri": "p2", "name": "Two", "images": [{"url": "art", "width": null}], "items": {"total": 4}}]}`)
		default:
			track := `{"track": {"uri": "t1", "name": "Song", "artists": [{"name": "A"}, {"name": "B"}], "album": {"images": [{"url": "art"}]}}}`
			io.WriteString(w, `{"items": [`+track+`,`+track+`]}`)
		}
	})
	playlists, err := client.Playlists(context.Background(), "ding")
	if err != nil || !slices.Equal(playlists, []Playlist{{"p1", "One", "", 3}, {"p2", "Two", "art", 4}}) {
		t.Fatalf("playlists = %+v, %v", playlists, err)
	}
	recent, err := client.Recent(context.Background(), "ding")
	if err != nil || len(recent) != 1 || !slices.Equal(recent[0].Artists, []string{"A", "B"}) {
		t.Fatalf("recent = %+v, %v", recent, err)
	}
}

func TestCoversAreAsLargeAsARowNeeds(t *testing.T) {
	large, right, small := image{"large", 640}, image{"right", 300}, image{"small", 64}
	for _, test := range []struct {
		pictures images
		want     string
	}{
		{images{large, right, small}, "right"},
		{images{small, right, large}, "right"},
		{images{large, small}, "large"},
		{images{small, {"wider", 160}}, "wider"},
		{images{{"first", 0}, {"second", 0}}, "first"},
		{nil, ""},
	} {
		if got := test.pictures.cover(); got != test.want {
			t.Errorf("%v: %q, want %q", test.pictures, got, test.want)
		}
	}
}
