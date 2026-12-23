package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// spotify stands in for Spotify's two hosts and records the forms it was sent.
type spotify struct {
	forms  []url.Values
	reply  map[string]any
	status int
}

func (s *spotify) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/me" {
		json.NewEncoder(w).Encode(map[string]string{"id": "user-1", "display_name": "Guest"})
		return
	}
	r.ParseForm()
	s.forms = append(s.forms, r.PostForm)
	w.WriteHeader(s.status)
	json.NewEncoder(w).Encode(s.reply)
}

func open(t *testing.T, path string, fake *spotify) *Store {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	store, err := Open(path, "client")
	if err != nil {
		t.Fatal(err)
	}
	store.tokenURL, store.profileURL = server.URL+"/token", server.URL+"/me"
	return store
}

func signIn(t *testing.T, store *Store, device string) {
	t.Helper()
	page, err := store.Begin(device)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(page)
	if account, err := store.Finish(context.Background(), device, "code", parsed.Query().Get("state")); err != nil || account.ID != "user-1" {
		t.Fatalf("Finish = %+v, %v", account, err)
	}
}

func TestSignInRefreshAndRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	fake := &spotify{status: 200, reply: map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600}}
	store := open(t, path, fake)
	ctx := context.Background()

	page, err := store.Begin("phone")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(page)
	state := parsed.Query().Get("state")
	if parsed.Query().Get("redirect_uri") != Redirect || parsed.Query().Get("code_challenge") == "" {
		t.Fatalf("page = %s", page)
	}
	if _, err := store.Finish(ctx, "other", "code", state); !errors.Is(err, ErrLogin) {
		t.Fatalf("another device finished the sign-in: %v", err)
	}
	if _, err := store.Finish(ctx, "phone", "code", state); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Finish(ctx, "phone", "code", state); !errors.Is(err, ErrLogin) {
		t.Fatalf("a sign-in finished twice: %v", err)
	}
	if fake.forms[0].Get("code_verifier") == "" {
		t.Fatal("no verifier was sent")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file = %v, %v", info, err)
	}

	if token, err := store.AccessToken(ctx, "phone", ""); err != nil || token != "a1" || len(fake.forms) != 1 {
		t.Fatalf("a good token was refreshed: %q, %v", token, err)
	}
	fake.reply = map[string]any{"access_token": "a2", "expires_in": 3600}
	if token, err := store.AccessToken(ctx, "phone", "a1"); err != nil || token != "a2" {
		t.Fatalf("refused token: %q, %v", token, err)
	}
	if token, err := store.AccessToken(ctx, "phone", "a1"); err != nil || token != "a2" || len(fake.forms) != 2 {
		t.Fatalf("a second caller refreshed again: %q, %v", token, err)
	}

	again := open(t, path, fake)
	if again.records["phone"].RefreshToken != "r1" {
		t.Fatal("the refresh token was lost")
	}
	fake.status, fake.reply = 503, map[string]any{}
	if _, err := again.AccessToken(ctx, "phone", "a2"); err == nil || errors.Is(err, ErrNotConnected) {
		t.Fatalf("an outage signed the account out: %v", err)
	}
	fake.status, fake.reply = 400, map[string]any{"error": "invalid_grant"}
	if _, err := again.AccessToken(ctx, "phone", "a2"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("revoked: %v", err)
	}
	if _, connected := again.Of("phone"); connected {
		t.Fatal("a revoked account stayed")
	}
}

func TestAConnectionEnds180DaysAfterTheSignIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	fake := &spotify{status: 200, reply: map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600}}
	store := open(t, path, fake)
	signIn(t, store, "phone")
	if account, _ := store.Of("phone"); account.Until != time.Now().AddDate(0, 0, 180).Format(time.DateOnly) {
		t.Fatalf("signed in just now, until %q", account.Until)
	}

	began := store.records["phone"]
	began.AuthorizedAt = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	store.records["phone"] = began
	// Neither a refresh nor a new refresh token prolongs it, and it outlives a restart.
	held := "a1"
	for _, reply := range []map[string]any{
		{"access_token": "a2", "expires_in": 3600},
		{"access_token": "a3", "refresh_token": "r2", "expires_in": 3600},
	} {
		fake.reply = reply
		fresh, err := store.AccessToken(context.Background(), "phone", held)
		if err != nil || fresh != reply["access_token"] {
			t.Fatalf("refresh: %q, %v", fresh, err)
		}
		held = fresh
		store = open(t, path, fake)
		if account, _ := store.Of("phone"); account.Until != "2027-06-20" {
			t.Fatalf("after a refresh: until %q", account.Until)
		}
	}

	began.AuthorizedAt = time.Time{}
	store.records["phone"] = began
	if account, _ := store.Of("phone"); account != (Account{ID: "user-1", Name: "Guest"}) {
		t.Fatalf("connected before the day was kept: %+v", account)
	}
}

func TestKeepAndExpiry(t *testing.T) {
	fake := &spotify{status: 200, reply: map[string]any{"access_token": "a", "refresh_token": "r", "expires_in": 3600}}
	store := open(t, filepath.Join(t.TempDir(), "accounts.json"), fake)
	signIn(t, store, "one")
	signIn(t, store, "two")
	if err := store.Keep([]string{"two", "three"}); err != nil {
		t.Fatal(err)
	}
	if _, connected := store.Of("one"); connected {
		t.Fatal("an unregistered device kept its account")
	}
	if _, connected := store.Of("two"); !connected {
		t.Fatal("a registered device lost its account")
	}
	if err := store.Remove("two"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AccessToken(context.Background(), "two", ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("removed: %v", err)
	}

	page, _ := store.Begin("one")
	parsed, _ := url.Parse(page)
	state := parsed.Query().Get("state")
	old := store.logins[state]
	old.began = time.Now().Add(-time.Hour)
	store.logins[state] = old
	if _, err := store.Finish(context.Background(), "one", "code", state); !errors.Is(err, ErrLogin) {
		t.Fatalf("an old sign-in finished: %v", err)
	}
}
