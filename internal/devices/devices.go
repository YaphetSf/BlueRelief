// Package devices checks a request's device key against Incandenza's registry,
// ~/.config/incandenza/devices.toml. The contract is Incandenza's docs/devices.md.
package devices

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Device struct {
	Name     string
	Admin    bool
	Services []string
}

// Allows reports whether the key reaches a service: an admin's reaches every one.
func (d Device) Allows(service string) bool {
	return d.Admin || slices.Contains(d.Services, service)
}

type stamp struct {
	modified time.Time
	size     int64
}

// Why a key does not get in. While the registry cannot be read or understood
// nobody does, and nobody is told that their key is gone.
var (
	ErrUnknown    = errors.New("unknown device key")
	ErrUnreadable = errors.New("the device registry cannot be read")
)

// Registry rereads its file whenever it changes.
type Registry struct {
	path string

	mu      sync.Mutex
	stamp   *stamp
	devices map[string]Device
}

func NewRegistry(path string) *Registry {
	return &Registry{path: path}
}

func (r *Registry) reload() {
	info, err := os.Stat(r.path)
	if err != nil {
		r.stamp, r.devices = nil, nil
		return
	}
	now := stamp{info.ModTime(), info.Size()}
	if r.stamp != nil && *r.stamp == now {
		return
	}
	r.stamp, r.devices = nil, nil
	text, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	devices, err := parse(string(text))
	if err != nil {
		return
	}
	r.stamp, r.devices = &now, devices
}

// Verify returns the device an Authorization header's key belongs to.
func (r *Registry) Verify(authorization string) (Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reload()
	if r.stamp == nil {
		return Device{}, ErrUnreadable
	}
	scheme, key, _ := strings.Cut(authorization, " ")
	digest := sha256.Sum256([]byte(key))
	device, known := r.devices[hex.EncodeToString(digest[:])]
	if !strings.EqualFold(scheme, "bearer") || !known {
		return Device{}, ErrUnknown
	}
	return device, nil
}

// Names lists the registered devices.
func (r *Registry) Names() ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reload()
	if r.stamp == nil {
		return nil, ErrUnreadable
	}
	names := make([]string, 0, len(r.devices))
	for _, device := range r.devices {
		names = append(names, device.Name)
	}
	return names, nil
}

var (
	digestShape  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	serviceShape = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	errRegistry  = errors.New("invalid device registry")
)

// parse reads the TOML that Incandenza's hub/devices.py writes: [[device]]
// tables of strings, booleans and one-line string arrays. Anything else is an
// error, never skipped.
func parse(text string) (map[string]Device, error) {
	var tables []map[string]any
	for number, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "[[device]]" {
			tables = append(tables, map[string]any{})
			continue
		}
		name, raw, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !found || len(tables) == 0 {
			return nil, fmt.Errorf("%w: line %d", errRegistry, number+1)
		}
		table := tables[len(tables)-1]
		value, err := parseValue(strings.TrimSpace(raw))
		if _, twice := table[name]; err != nil || twice {
			return nil, fmt.Errorf("%w: line %d", errRegistry, number+1)
		}
		table[name] = value
	}

	devices := map[string]Device{}
	names := map[string]bool{}
	for _, table := range tables {
		name, named := table["name"].(string)
		digest, hashed := table["sha256"].(string)
		admin, ranked := table["admin"].(bool)
		services := []string{}
		if listed, present := table["services"]; present {
			list, valid := listed.([]string)
			if !valid {
				return nil, errRegistry
			}
			services = list
		}
		distinct := slices.Clone(services)
		slices.Sort(distinct)
		if !named || strings.TrimSpace(name) == "" || !hashed || !digestShape.MatchString(digest) || !ranked ||
			names[name] || len(slices.Compact(distinct)) != len(services) ||
			slices.ContainsFunc(services, func(service string) bool { return !serviceShape.MatchString(service) }) {
			return nil, errRegistry
		}
		if _, twice := devices[digest]; twice {
			return nil, errRegistry
		}
		names[name] = true
		devices[digest] = Device{Name: name, Admin: admin, Services: services}
	}
	return devices, nil
}

func parseValue(raw string) (any, error) {
	switch {
	case raw == "true":
		return true, nil
	case raw == "false":
		return false, nil
	case strings.HasPrefix(raw, `"`):
		return strconv.Unquote(raw)
	case strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]"):
		list := []string{}
		rest := strings.TrimSpace(raw[1 : len(raw)-1])
		for rest != "" {
			quoted, err := strconv.QuotedPrefix(rest)
			if err != nil || quoted[0] != '"' {
				return nil, errRegistry
			}
			item, err := strconv.Unquote(quoted)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
			rest = strings.TrimSpace(rest[len(quoted):])
			if rest == "" {
				break
			}
			if !strings.HasPrefix(rest, ",") {
				return nil, errRegistry
			}
			rest = strings.TrimSpace(rest[1:])
		}
		return list, nil
	}
	return nil, errRegistry
}
