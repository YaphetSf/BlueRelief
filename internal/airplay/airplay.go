// Package airplay follows and controls AirPlay on the speaker: shairport-sync,
// over its MPRIS interface on the system bus.
package airplay

import (
	"cmp"
	"context"
	"errors"
	"log"
	"math"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"

	"bluerelief/internal/state"
)

const (
	name   = "org.mpris.MediaPlayer2.ShairportSync"
	object = "/org/mpris/MediaPlayer2"
	player = "org.mpris.MediaPlayer2.Player"

	properties = "org.freedesktop.DBus.Properties"

	retry       = 10 * time.Second
	answerLimit = 3 * time.Second
	// look is how often the position is asked for: shairport-sync tells it to
	// nobody who does not ask. One that has not moved for as long as stands has stopped.
	look   = 2 * time.Second
	stands = 1500 * time.Millisecond
)

type Player struct{}

func (Player) Play(ctx context.Context) error     { return call(ctx, "Play") }
func (Player) Pause(ctx context.Context) error    { return call(ctx, "Pause") }
func (Player) Next(ctx context.Context) error     { return call(ctx, "Next") }
func (Player) Previous(ctx context.Context) error { return call(ctx, "Previous") }

func (Player) Volume(ctx context.Context, percent int) error {
	return call(ctx, "SetVolume", float64(percent)/100)
}

func call(ctx context.Context, method string, arguments ...any) error {
	ctx, cancel := context.WithTimeout(ctx, answerLimit)
	defer cancel()
	bus, err := dbus.SystemBus()
	if err == nil {
		err = bus.Object(name, object).CallWithContext(ctx, player+"."+method, dbus.FlagNoAutoStart, arguments...).Err
	}
	if err != nil {
		log.Printf("AirPlay %s: %v", method, err)
		return errors.New("AirPlay did not answer")
	}
	return nil
}

// Follow reports what AirPlay does on the speaker, on every change, until ctx ends.
func (Player) Follow(ctx context.Context, report func(state.State)) {
	for {
		err := follow(ctx, report)
		if ctx.Err() != nil {
			return
		}
		log.Printf("lost the system bus: %v", err)
		report(state.State{})
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

func follow(ctx context.Context, report func(state.State)) error {
	bus, err := dbus.SystemBus()
	if err != nil {
		return err
	}
	changes := make(chan *dbus.Signal, 16)
	bus.Signal(changes)
	defer bus.RemoveSignal(changes)
	for _, rule := range [][]dbus.MatchOption{
		{dbus.WithMatchSender(name), dbus.WithMatchObjectPath(object), dbus.WithMatchInterface(properties)},
		// It has crashed, was switched off, or is back.
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, name)},
	} {
		if err := bus.AddMatchSignalContext(ctx, rule...); err != nil {
			return err
		}
	}
	again := time.NewTicker(look)
	defer again.Stop()
	var pace pace
	for {
		report(pace.judge(ask(ctx, bus), time.Now()))
		select {
		case _, open := <-changes:
			if !open {
				return errors.New("it closed the connection")
			}
		case <-again.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ask reads all that shairport-sync knows; nothing when it is not there. The
// name of the phone is on an interface of its own.
func ask(ctx context.Context, bus *dbus.Conn) state.State {
	ctx, cancel := context.WithTimeout(ctx, answerLimit)
	defer cancel()
	var told map[string]dbus.Variant
	if bus.Object(name, object).CallWithContext(ctx, properties+".GetAll", dbus.FlagNoAutoStart, player).Store(&told) != nil {
		return state.State{}
	}
	now := stateOf(told, time.Now())
	if now.Source.Active {
		var phone dbus.Variant
		bus.Object("org.gnome.ShairportSync", "/org/gnome/ShairportSync").CallWithContext(ctx, properties+".Get",
			dbus.FlagNoAutoStart, "org.gnome.ShairportSync.RemoteControl", "ClientName").Store(&phone)
		now.Source.Sender, _ = phone.Value().(string)
	}
	return now
}

func stateOf(told map[string]dbus.Variant, at time.Time) state.State {
	// It can play from when a phone starts until it leaves.
	now := state.State{Source: state.Source{Kind: state.AirPlay, Active: value[bool](told, "CanPlay")}}
	if !now.Source.Active {
		return now
	}
	playing := value[string](told, "PlaybackStatus") == "Playing"
	now.Playback = state.Playback{
		IsPlaying:         playing,
		Sounds:            playing,
		PositionMS:        int(value[int64](told, "Position") / 1000),
		PositionUpdatedAt: at,
		Speed:             1,
	}
	volume := int(math.Round(value[float64](told, "Volume") * 100))
	now.Settings.VolumePercent = &volume
	song := value[map[string]dbus.Variant](told, "Metadata")
	title := value[string](song, "xesam:title")
	number := strings.TrimPrefix(string(value[dbus.ObjectPath](song, "mpris:trackid")), "/org/gnome/ShairportSync/")
	now.Track = &state.Track{
		ID:         "airplay:" + cmp.Or(number, title),
		Name:       title,
		DurationMS: int(value[int64](song, "mpris:length") / 1000),
		Album:      value[string](song, "xesam:album"),
		Artists:    value[[]string](song, "xesam:artist"),
	}
	if cover, saved := strings.CutPrefix(value[string](song, "mpris:artUrl"), "file:///"); saved {
		now.Track.Cover = "/" + cover
	}
	return now
}

// value is one of the things told, or T's zero when it was not.
func value[T any](told map[string]dbus.Variant, name string) T {
	found, _ := told[name].Value().(T)
	return found
}

// pace is how the position goes. shairport-sync says that it plays while a phone
// has paused, but the position stands still then.
type pace struct {
	positionMS int
	since      time.Time
	runs       bool
}

func (p *pace) judge(now state.State, at time.Time) state.State {
	playback := &now.Playback
	if !playback.IsPlaying {
		*p = pace{}
		return now
	}
	passed := at.Sub(p.since)
	ran := time.Duration(playback.PositionMS-p.positionMS) * time.Millisecond
	switch {
	case p.since.IsZero() || ran != 0:
		p.runs = p.runs || ran > 0 && ran < passed+time.Second && !p.since.IsZero()
		p.positionMS, p.since = playback.PositionMS, at
	case passed < stands:
	case p.runs:
		playback.IsPlaying, playback.Sounds = false, false
	default:
		// This phone does not tell where it is.
		playback.Speed = 0
	}
	return now
}
