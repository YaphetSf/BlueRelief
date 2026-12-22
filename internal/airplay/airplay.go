// Package airplay controls the current AirPlay session through shairport-sync's MPRIS bus.
package airplay

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type Player struct{}

func (Player) Play(ctx context.Context) error     { return call(ctx, "Play") }
func (Player) Pause(ctx context.Context) error    { return call(ctx, "Pause") }
func (Player) Next(ctx context.Context) error     { return call(ctx, "Next") }
func (Player) Previous(ctx context.Context) error { return call(ctx, "Previous") }

func (Player) Volume(ctx context.Context, percent int) error {
	return call(ctx, "SetVolume", "d", fmt.Sprintf("%.2f", float64(percent)/100))
}

func call(ctx context.Context, method string, arguments ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	command := append([]string{"--system", "call", "org.mpris.MediaPlayer2.ShairportSync", "/org/mpris/MediaPlayer2",
		"org.mpris.MediaPlayer2.Player", method}, arguments...)
	if output, err := exec.CommandContext(ctx, "busctl", command...).CombinedOutput(); err != nil {
		return fmt.Errorf("AirPlay %s: %w: %s", method, err, strings.TrimSpace(string(output)))
	}
	return nil
}
