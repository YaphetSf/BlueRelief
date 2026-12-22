// bluerelief-server is the music service Incandenza talks to.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"bluerelief/internal/accounts"
	"bluerelief/internal/airplay"
	"bluerelief/internal/devices"
	"bluerelief/internal/server"
	"bluerelief/internal/soloist"
	"bluerelief/internal/spotify"
)

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	addr := flag.String("addr", ":8085", "HTTP listen address")
	speakerAddr := flag.String("soloist", "127.0.0.1:9091", "Spotify Soloist's WebSocket")
	airPlayPath := flag.String("airplay", "/run/BlueRelief/airplay.json", "what airplay-event writes")
	artworkPath := flag.String("artwork", "/run/BlueRelief/airplay-artwork", "the current AirPlay artwork")
	accountsPath := flag.String("accounts", "/var/lib/BlueRelief/accounts.json", "each device key's Spotify account")
	registryPath := flag.String("devices", filepath.Join(home, ".config/incandenza/devices.toml"), "Incandenza's device keys")
	flag.Parse()
	log.SetFlags(0)

	speaker := os.Getenv("SPOTIFY_DEVICE_NAME")
	if speaker == "" {
		speaker = "BlueRelief"
	}
	store, err := accounts.Open(*accountsPath, os.Getenv("SPOTIFY_CLIENT_ID"))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	music := &server.Server{
		Registry:    devices.NewRegistry(*registryPath),
		Accounts:    store,
		Speaker:     soloist.Player{Addr: *speakerAddr},
		AirPlay:     airplay.Player{},
		Library:     spotify.NewClient(store, speaker),
		AirPlayPath: *airPlayPath,
		ArtworkPath: *artworkPath,
	}
	listener := &http.Server{Addr: *addr, Handler: music.Handler(ctx), ReadHeaderTimeout: 5 * time.Second}
	go music.Watch(ctx)
	go music.Prune(ctx)
	go func() {
		<-ctx.Done()
		closing, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		listener.Shutdown(closing)
	}()
	log.Printf("listening on %s", *addr)
	if err := listener.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
