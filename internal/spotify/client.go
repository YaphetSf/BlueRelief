// Package spotify is the part of the Spotify Web API BlueRelief uses: the
// player, always aimed at the speaker, and two library lists.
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
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoSpeaker means the account cannot see BlueRelief: another account has
// it, or librespot has restarted without a sign-in.
var ErrNoSpeaker = errors.New("Choose BlueRelief in Spotify first")

// Refusal is a player command or a read that Spotify answered with a reason.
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

// Play resumes, or starts a context or a list of tracks when one is given.
func (c *Client) Play(ctx context.Context, device, playContext string, tracks []string) error {
	var body any
	if playContext != "" {
		body = map[string]any{"context_uri": playContext}
	} else if len(tracks) > 0 {
		body = map[string]any{"uris": tracks}
	}
	return c.command(ctx, device, http.MethodPut, "play", nil, body)
}

func (c *Client) Pause(ctx context.Context, device string) error {
	return c.command(ctx, device, http.MethodPut, "pause", nil, nil)
}

func (c *Client) Next(ctx context.Context, device string) error {
	return c.command(ctx, device, http.MethodPost, "next", nil, nil)
}

func (c *Client) Previous(ctx context.Context, device string) error {
	return c.command(ctx, device, http.MethodPost, "previous", nil, nil)
}

func (c *Client) Seek(ctx context.Context, device string, positionMS int) error {
	return c.command(ctx, device, http.MethodPut, "seek", url.Values{"position_ms": {strconv.Itoa(positionMS)}}, nil)
}

func (c *Client) Volume(ctx context.Context, device string, percent int) error {
	return c.command(ctx, device, http.MethodPut, "volume", url.Values{"volume_percent": {strconv.Itoa(percent)}}, nil)
}

func (c *Client) Shuffle(ctx context.Context, device string, on bool) error {
	return c.command(ctx, device, http.MethodPut, "shuffle", url.Values{"state": {strconv.FormatBool(on)}}, nil)
}

// Repeat takes Spotify's own words: off, context or track.
func (c *Client) Repeat(ctx context.Context, device, mode string) error {
	return c.command(ctx, device, http.MethodPut, "repeat", url.Values{"state": {mode}}, nil)
}

// command names the speaker on every call, so it never reaches a phone or a
// Mac the account is playing on instead. Spotify forgets a speaker's ID when
// it leaves, so a command that finds none looks once more.
func (c *Client) command(ctx context.Context, device, method, action string, query url.Values, body any) error {
	id, cached, err := c.find(ctx, device)
	if err != nil {
		return err
	}
	if query == nil {
		query = url.Values{}
	}
	send := func(id string) error {
		query.Set("device_id", id)
		return c.do(ctx, device, method, "/me/player/"+action+"?"+query.Encode(), body, nil)
	}
	err = send(id)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound {
		return err
	}
	c.mu.Lock()
	delete(c.ids, device)
	c.mu.Unlock()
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

type images []struct {
	URL string `json:"url"`
}

func (i images) first() string {
	if len(i) == 0 {
		return ""
	}
	return i[0].URL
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
				playlists = append(playlists, Playlist{item.URI, item.Name, item.Images.first(), item.Items.Total})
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
		tracks = append(tracks, Track{item.Track.URI, item.Track.Name, artists, item.Track.Album.Images.first()})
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
