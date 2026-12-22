// bluerelief-server is the music service Incandenza talks to.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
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
	peoplePath := flag.String("soloist", "/var/lib/soloist/people", "a folder for everyone in SPOTIFY_PEOPLE, with their Spotify Soloist's data")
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
	speakers := map[string]server.Speaker{}
	for _, person := range strings.Fields(os.Getenv("SPOTIFY_PEOPLE")) {
		speakers[person] = soloist.Player{Data: filepath.Join(*peoplePath, person, "data")}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	music := &server.Server{
		Registry:    devices.NewRegistry(*registryPath),
		Accounts:    store,
		Speakers:    speakers,
		Reveal:      reveal,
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

// reveal lifts the unit's own IPAddressDeny=, which keeps the home network from
// one person's Soloist, or puts it back.
func reveal(ctx context.Context, person string, on bool) error {
	command := []string{"-n", "systemctl", "set-property", "--runtime", "bluerelief-spotify@" + person + ".service"}
	if on {
		command = append(command, "IPAddressDeny=")
	} else {
		command = append(command, "IPAddressDeny=multicast", "IPAddressDeny=192.168.0.0/16")
	}
	said, err := exec.CommandContext(ctx, "sudo", command...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(said)))
	}
	return nil
}
