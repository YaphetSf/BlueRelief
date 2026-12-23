// Package spotify is the part of the Spotify Web API BlueRelief uses, as each
// person's own account: two library lists, and playing from them on the speaker.
package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const coverWidth = 300

// ErrNoSpeaker means the account cannot see BlueRelief: another one is signed in there.
var ErrNoSpeaker = errors.New("BlueRelief is not in your Spotify")

// Refusal is a request that Spotify answered with a reason.
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Tokens gives a device's access token; refused is one Spotify has just turned down.
type Tokens interface {
	AccessToken(ctx context.Context, device, refused string) (string, error)
}

// Client acts as whichever device's account a call names.
type Client struct {
	tokens  Tokens
	speaker string
	base    string
	client  *http.Client

	mu  sync.Mutex
	ids map[string]string
}

func NewClient(tokens Tokens, speaker string) *Client {
	return NewClientAt("https://api.spotify.com/v1", tokens, speaker)
}

// NewClientAt talks to the Web API at another address, for tests.
func NewClientAt(base string, tokens Tokens, speaker string) *Client {
	return &Client{
		tokens:  tokens,
		speaker: speaker,
		base:    base,
		client:  &http.Client{Timeout: 8 * time.Second},
		ids:     map[string]string{},
	}
}

// Forget drops what is cached for a device whose account changed.
func (c *Client) Forget(device string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.ids, device)
}

// Play starts a context, or a list of tracks when none is given. It names the
// speaker, so it never reaches a phone or a Mac the account is playing on
// instead. Spotify forgets a speaker's ID when it leaves, so a play that finds
// none looks once more.
func (c *Client) Play(ctx context.Context, device, playContext string, tracks []string) error {
	body := map[string]any{"uris": tracks}
	if playContext != "" {
		body = map[string]any{"context_uri": playContext}
	}
	send := func(id string) error {
		return c.do(ctx, device, http.MethodPut, "/me/player/play?"+url.Values{"device_id": {id}}.Encode(), body, nil)
	}
	id, cached, err := c.find(ctx, device)
	if err != nil {
		return err
	}
	err = send(id)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound {
		return err
	}
	c.Forget(device)
	if !cached {
		return ErrNoSpeaker
	}
	if id, _, err = c.find(ctx, device); err != nil {
		return err
	}
	return send(id)
}

func (c *Client) find(ctx context.Context, device string) (id string, cached bool, err error) {
	c.mu.Lock()
	id, cached = c.ids[device]
	c.mu.Unlock()
	if cached {
		return id, true, nil
	}
	var reply struct {
		Devices []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"devices"`
	}
	if err := c.do(ctx, device, http.MethodGet, "/me/player/devices", nil, &reply); err != nil {
		return "", false, err
	}
	for _, found := range reply.Devices {
		if found.Name == c.speaker && found.ID != "" {
			c.mu.Lock()
			c.ids[device] = found.ID
			c.mu.Unlock()
			return found.ID, false, nil
		}
	}
	return "", false, ErrNoSpeaker
}

type Playlist struct {
	URI     string `json:"uri"`
	Name    string `json:"name"`
	Artwork string `json:"artwork,omitempty"`
	Tracks  int    `json:"tracks"`
}

type image struct {
	URL   string `json:"url"`
	Width int    `json:"width"`
}

type images []image

// cover is the smallest that is sharp in a row of a list, else the widest. Of
// some Spotify does not know the width.
func (i images) cover() (url string) {
	slices.SortStableFunc(i, func(a, b image) int { return b.Width - a.Width })
	for at, image := range i {
		if at == 0 || image.Width >= coverWidth {
			url = image.URL
		}
	}
	return url
}

// Playlists reads the account's first 200.
func (c *Client) Playlists(ctx context.Context, device string) ([]Playlist, error) {
	playlists := []Playlist{}
	for offset := 0; offset < 200; offset += 50 {
		var page struct {
			Next  string `json:"next"`
			Items []*struct {
				URI    string `json:"uri"`
				Name   string `json:"name"`
				Images images `json:"images"`
				Items  struct {
					Total int `json:"total"`
				} `json:"items"`
			} `json:"items"`
		}
		if err := c.do(ctx, device, http.MethodGet, fmt.Sprintf("/me/playlists?limit=50&offset=%d", offset), nil, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if item != nil {
				playlists = append(playlists, Playlist{item.URI, item.Name, item.Images.cover(), item.Items.Total})
			}
		}
		if page.Next == "" {
			break
		}
	}
	return playlists, nil
}

type Track struct {
	URI     string   `json:"uri"`
	Name    string   `json:"name"`
	Artists []string `json:"artists"`
	Artwork string   `json:"artwork,omitempty"`
}

// Recent lists the last tracks played, each once, newest first.
func (c *Client) Recent(ctx context.Context, device string) ([]Track, error) {
	var page struct {
		Items []struct {
			Track struct {
				URI     string `json:"uri"`
				Name    string `json:"name"`
				Artists []struct {
					Name string `json:"name"`
				} `json:"artists"`
				Album struct {
					Images images `json:"images"`
				} `json:"album"`
			} `json:"track"`
		} `json:"items"`
	}
	if err := c.do(ctx, device, http.MethodGet, "/me/player/recently-played?limit=50", nil, &page); err != nil {
		return nil, err
	}
	tracks := []Track{}
	seen := map[string]bool{}
	for _, item := range page.Items {
		if item.Track.URI == "" || seen[item.Track.URI] {
			continue
		}
		seen[item.Track.URI] = true
		artists := []string{}
		for _, artist := range item.Track.Artists {
			artists = append(artists, artist.Name)
		}
		tracks = append(tracks, Track{item.Track.URI, item.Track.Name, artists, item.Track.Album.Images.cover()})
	}
	return tracks, nil
}

func (c *Client) do(ctx context.Context, device, method, path string, body, reply any) error {
	response, token, err := c.send(ctx, device, method, path, body, "")
	if err == nil && response.StatusCode == http.StatusUnauthorized {
		response.Body.Close()
		response, _, err = c.send(ctx, device, method, path, body, token)
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return err
	}
	if response.StatusCode >= 300 {
		var refused struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		json.Unmarshal(data, &refused)
		message := strings.TrimPrefix(refused.Error.Message, "Player command failed: ")
		if message == "" {
			message = fmt.Sprintf("Spotify answered %d", response.StatusCode)
		}
		return &Refusal{response.StatusCode, message}
	}
	if reply == nil {
		return nil
	}
	return json.Unmarshal(data, reply)
}

func (c *Client) send(ctx context.Context, device, method, path string, body any, refused string) (*http.Response, string, error) {
	token, err := c.tokens.AccessToken(ctx, device, refused)
	if err != nil {
		return nil, "", err
	}
	var content io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
		content = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, content)
	if err != nil {
		return nil, "", err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	return response, token, err
}
