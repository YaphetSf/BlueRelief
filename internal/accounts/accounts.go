// Package accounts keeps each device key's own Spotify account: the sign-in
// (OAuth with PKCE) and the tokens it yields.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Redirect is where Spotify hands the sign-in back to the app. It is
// registered with the Spotify app that SPOTIFY_CLIENT_ID names.
const Redirect = "incandenza-spotify://callback"

const loginLifetime = 10 * time.Minute

// lifetimeDays is when Spotify ends a sign-in. Refreshing its tokens does not prolong it.
const lifetimeDays = 180

var scopes = []string{
	"user-read-playback-state",
	"user-modify-playback-state",
	"playlist-read-private",
	"playlist-read-collaborative",
	"user-read-recently-played",
	// For Incandenza's DJ, which keeps songs for them and can leave out those they have.
	"user-library-read",
	"user-library-modify",
	"playlist-modify-private",
	"playlist-modify-public",
}

var (
	ErrNotConnected = errors.New("Connect Spotify in Settings first")
	ErrLogin        = errors.New("That Spotify sign-in has expired")
)

// Account is a person on Spotify; ID is their Spotify user name.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Until is the day the connection ends, or empty for one made before its day was kept.
	Until string `json:"until,omitempty"`
}

type record struct {
	Account
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	AuthorizedAt time.Time `json:"authorized_at,omitzero"`
}

func (r record) account() Account {
	account := r.Account
	if !r.AuthorizedAt.IsZero() {
		account.Until = r.AuthorizedAt.AddDate(0, 0, lifetimeDays).Format(time.DateOnly)
	}
	return account
}

type login struct {
	device   string
	verifier string
	began    time.Time
}

// Store holds one account per device, on disk at path.
type Store struct {
	path         string
	clientID     string
	client       *http.Client
	authorizeURL string
	tokenURL     string
	profileURL   string

	mu         sync.Mutex
	records    map[string]record
	logins     map[string]login
	refreshing map[string]*sync.Mutex
}

func Open(path, clientID string) (*Store, error) {
	store := &Store{
		path:         path,
		clientID:     clientID,
		client:       &http.Client{Timeout: 10 * time.Second},
		authorizeURL: "https://accounts.spotify.com/authorize",
		tokenURL:     "https://accounts.spotify.com/api/token",
		profileURL:   "https://api.spotify.com/v1/me",
		records:      map[string]record{},
		logins:       map[string]login{},
		refreshing:   map[string]*sync.Mutex{},
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &store.records); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return store, nil
}

// Of is the account a device connected.
func (s *Store) Of(device string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, connected := s.records[device]
	return record.account(), connected
}

// Begin starts a sign-in and returns the Spotify page that asks for it.
func (s *Store) Begin(device string) (string, error) {
	if s.clientID == "" {
		return "", errors.New("SPOTIFY_CLIENT_ID is not set on BlueRelief")
	}
	state, verifier := random(), random()
	s.mu.Lock()
	for old, login := range s.logins {
		if login.device == device || time.Since(login.began) > loginLifetime {
			delete(s.logins, old)
		}
	}
	s.logins[state] = login{device: device, verifier: verifier, began: time.Now()}
	s.mu.Unlock()
	challenge := sha256.Sum256([]byte(verifier))
	return s.authorizeURL + "?" + url.Values{
		"client_id":             {s.clientID},
		"response_type":         {"code"},
		"redirect_uri":          {Redirect},
		"code_challenge_method": {"S256"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"state":                 {state},
		"scope":                 {strings.Join(scopes, " ")},
		"show_dialog":           {"true"},
	}.Encode(), nil
}

// Finish trades the code Spotify gave the app for the device's account.
func (s *Store) Finish(ctx context.Context, device, code, state string) (Account, error) {
	s.mu.Lock()
	login, begun := s.logins[state]
	if begun && login.device == device {
		delete(s.logins, state)
	}
	s.mu.Unlock()
	if !begun || login.device != device || code == "" || time.Since(login.began) > loginLifetime {
		return Account{}, ErrLogin
	}
	fresh, err := s.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {Redirect},
		"client_id":     {s.clientID},
		"code_verifier": {login.verifier},
	})
	if err != nil {
		return Account{}, err
	}
	if fresh.RefreshToken == "" {
		return Account{}, errors.New("Spotify returned no refresh token")
	}
	if fresh.Account, err = s.profile(ctx, fresh.AccessToken); err != nil {
		return Account{}, err
	}
	fresh.AuthorizedAt = time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	return fresh.account(), s.change(func(records map[string]record) { records[device] = fresh })
}

// Remove forgets a device's account.
func (s *Store) Remove(device string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.change(func(records map[string]record) { delete(records, device) })
}

// Keep forgets the accounts of devices that are no longer registered.
func (s *Store) Keep(devices []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for device := range s.records {
		if !slices.Contains(devices, device) {
			return s.change(func(records map[string]record) {
				for device := range records {
					if !slices.Contains(devices, device) {
						delete(records, device)
					}
				}
			})
		}
	}
	return nil
}

// AccessToken returns a token good for another minute, refreshing one that is
// about to expire or that Spotify refused, which the caller passes as refused.
func (s *Store) AccessToken(ctx context.Context, device, refused string) (string, error) {
	s.mu.Lock()
	turn := s.refreshing[device]
	if turn == nil {
		turn = &sync.Mutex{}
		s.refreshing[device] = turn
	}
	s.mu.Unlock()
	turn.Lock()
	defer turn.Unlock()

	s.mu.Lock()
	held, connected := s.records[device]
	s.mu.Unlock()
	if !connected {
		return "", ErrNotConnected
	}
	if held.AccessToken != refused && time.Until(held.ExpiresAt) > time.Minute {
		return held.AccessToken, nil
	}
	fresh, err := s.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {held.RefreshToken},
		"client_id":     {s.clientID},
	})
	if err != nil && !errors.Is(err, errRevoked) {
		return "", err
	}
	revoked := err != nil
	fresh.Account, fresh.AuthorizedAt = held.Account, held.AuthorizedAt
	if fresh.RefreshToken == "" {
		fresh.RefreshToken = held.RefreshToken
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The device may have connected another account, or none, meanwhile.
	if s.records[device].RefreshToken != held.RefreshToken {
		return "", ErrNotConnected
	}
	err = s.change(func(records map[string]record) {
		if revoked {
			delete(records, device)
		} else {
			records[device] = fresh
		}
	})
	if revoked {
		return "", ErrNotConnected
	}
	return fresh.AccessToken, err
}

// change writes the records before it takes them up. The caller holds s.mu.
func (s *Store) change(edit func(map[string]record)) error {
	next := make(map[string]record, len(s.records)+1)
	for device, record := range s.records {
		next[device] = record
	}
	edit(next)
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".accounts-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), s.path); err != nil {
		return err
	}
	s.records = next
	return nil
}

var errRevoked = errors.New("spotify: sign-in revoked")

func (s *Store) token(ctx context.Context, form url.Values) (record, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return record{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var reply struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	status, err := s.fetch(request, &reply)
	switch {
	case err != nil:
		return record{}, err
	case reply.Error == "invalid_grant":
		return record{}, errRevoked
	case status != http.StatusOK || reply.AccessToken == "":
		return record{}, fmt.Errorf("Spotify sign-in: %d %s", status, reply.Description)
	}
	return record{
		AccessToken:  reply.AccessToken,
		RefreshToken: reply.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(reply.ExpiresIn) * time.Second),
	}, nil
}

func (s *Store) profile(ctx context.Context, token string) (Account, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.profileURL, nil)
	if err != nil {
		return Account{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	var reply struct {
		ID   string `json:"id"`
		Name string `json:"display_name"`
	}
	status, err := s.fetch(request, &reply)
	if status == http.StatusForbidden {
		return Account{}, errors.New("Add this Spotify account to the app's users in the Spotify dashboard")
	}
	if err != nil {
		return Account{}, err
	}
	if status != http.StatusOK || reply.ID == "" {
		return Account{}, fmt.Errorf("Spotify profile: %d", status)
	}
	if reply.Name == "" {
		reply.Name = reply.ID
	}
	return Account{ID: reply.ID, Name: reply.Name}, nil
}

func (s *Store) fetch(request *http.Request, reply any) (int, error) {
	response, err := s.client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("Spotify did not answer: %w", err)
	}
	defer response.Body.Close()
	if err := json.NewDecoder(http.MaxBytesReader(nil, response.Body, 1<<20)).Decode(reply); err != nil {
		return response.StatusCode, fmt.Errorf("Spotify sent an unexpected reply: %d", response.StatusCode)
	}
	return response.StatusCode, nil
}

func random() string {
	bytes := make([]byte, 48)
	rand.Read(bytes)
	return base64.RawURLEncoding.EncodeToString(bytes)
}
