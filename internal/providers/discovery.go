package providers

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

// Discovered is a resource (Service or container) that carries keys for this instance.
type Discovered struct {
	// ID identifies the resource in logs, e.g. "minecraft/srv1" or a container name.
	ID string
	// Created breaks ties between resources claiming the same hostname: the oldest one wins.
	Created time.Time
	// Host is the backend host (DNS name or IP); Ports maps port names to numbers (Kubernetes only).
	Host  string
	Ports map[string]int
	// Keys are the annotations or labels of the resource.
	Keys map[string]string
}

// selection is what a resource asks this instance for.
type selection struct {
	hostnames []string
	backend   string
	isDefault bool
	opts      routes.Options
}

// selectFor reads the keys of instance from d. ok is false when d carries no keys for the instance.
//
//	<instance>.obsidian.kobblestone.io/hostnames: srv1.example.com,play.example.com
//	<instance>.obsidian.kobblestone.io/port:      "25565" or a Service port name; see below
//	<instance>.obsidian.kobblestone.io/default:   "true"
//
// Without a port key, the port named "minecraft" is used, else the only port, else 25565.
func selectFor(instance string, d Discovered) (sel selection, ok bool, err error) {
	hosts, hasHosts := d.Keys[Key(instance, KeyHostnames)]
	def := d.Keys[Key(instance, KeyDefault)]
	if !hasHosts && def == "" {
		return selection{}, false, nil
	}
	for h := range strings.SplitSeq(hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			sel.hostnames = append(sel.hostnames, h)
		}
	}
	switch strings.ToLower(strings.TrimSpace(def)) {
	case "", "false":
	case "true":
		sel.isDefault = true
	default:
		return selection{}, true, fmt.Errorf("%s: want true or false, got %q", Key(instance, KeyDefault), def)
	}
	port, err := resolvePort(d, d.Keys[Key(instance, KeyPort)])
	if err != nil {
		return selection{}, true, err
	}
	if sel.opts, err = optionsFor(instance, d.Keys); err != nil {
		return selection{}, true, err
	}
	sel.backend = fmt.Sprintf("%s:%d", d.Host, port)
	if strings.Contains(d.Host, ":") { // IPv6 address
		sel.backend = fmt.Sprintf("[%s]:%d", d.Host, port)
	}
	return sel, true, nil
}

// optionsFor reads the route options of instance from keys:
//
//	<instance>.obsidian.kobblestone.io/sleep-after:  "10m"
//	<instance>.obsidian.kobblestone.io/wake:         "true"
//	<instance>.obsidian.kobblestone.io/wake-hold:    "25s"
//	<instance>.obsidian.kobblestone.io/wake-motd:    "Sleeping, join to wake it up"
//	<instance>.obsidian.kobblestone.io/wake-message: "Starting, join again in a moment"
//
// Any wake-* key enables wake.
func optionsFor(instance string, keys map[string]string) (routes.Options, error) {
	var o routes.Options
	get := func(k string) (string, bool) {
		v, ok := keys[Key(instance, k)]
		return strings.TrimSpace(v), ok
	}
	if v, ok := get(KeySleepAfter); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return o, fmt.Errorf("%s: %w", Key(instance, KeySleepAfter), err)
		}
		o.Sleep = &routes.Sleep{After: routes.Duration(d)}
	}
	var w routes.Wake
	enabled := false
	if v, ok := get(KeyWake); ok {
		switch strings.ToLower(v) {
		case "true":
			enabled = true
		case "", "false":
		default:
			return o, fmt.Errorf("%s: want true or false, got %q", Key(instance, KeyWake), v)
		}
	}
	if v, ok := get(KeyWakeHold); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return o, fmt.Errorf("%s: %w", Key(instance, KeyWakeHold), err)
		}
		w.Hold, enabled = routes.Duration(d), true
	}
	if v, ok := get(KeyWakeMOTD); ok && v != "" {
		w.MOTD, enabled = v, true
	}
	if v, ok := get(KeyWakeMessage); ok && v != "" {
		w.Message, enabled = v, true
	}
	if enabled {
		o.Wake = &w
	}
	return o.Normalize()
}

func resolvePort(d Discovered, want string) (int, error) {
	want = strings.TrimSpace(want)
	if want != "" {
		if n, err := strconv.Atoi(want); err == nil {
			if n < 1 || n > 65535 {
				return 0, fmt.Errorf("port %d out of range", n)
			}
			return n, nil
		}
		if n, ok := d.Ports[want]; ok {
			return n, nil
		}
		return 0, fmt.Errorf("no port named %q", want)
	}
	if n, ok := d.Ports["minecraft"]; ok {
		return n, nil
	}
	if len(d.Ports) == 1 {
		for _, n := range d.Ports {
			return n, nil
		}
	}
	if len(d.Ports) > 1 {
		return 0, fmt.Errorf("several ports and none named \"minecraft\": set %s", KeyPort)
	}
	return 25565, nil
}

// sameRoutes reports whether two discovery states route the same, so unchanged states aren't reported again.
func sameRoutes(a, b State) bool {
	return a.Default == b.Default && maps.Equal(a.Routes, b.Routes) && a.DefaultOptions.Equal(b.DefaultOptions) &&
		maps.EqualFunc(a.Options, b.Options, routes.Options.Equal)
}

// discoveredState builds a provider state from the resources. Invalid keys skip that resource. When several
// resources claim a hostname or the default route, the oldest one wins (then the lowest ID), so the result is
// stable no matter in which order resources are seen.
func discoveredState(instance string, list []Discovered, log *slog.Logger) State {
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b Discovered) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	s := State{Routes: map[string]string{}, Options: map[string]routes.Options{}}
	owner := map[string]string{}
	defOwner := ""
	for _, d := range list {
		sel, ok, err := selectFor(instance, d)
		if !ok {
			continue
		}
		if err != nil {
			log.Warn("ignoring resource with invalid keys", "resource", d.ID, "error", err)
			continue
		}
		for _, h := range sel.hostnames {
			key := strings.ToLower(strings.TrimRight(h, "."))
			if o, taken := owner[key]; taken {
				log.Warn("hostname claimed by several resources, using the oldest", "hostname", h, "used", o, "ignored", d.ID)
				continue
			}
			owner[key] = d.ID
			s.Routes[h] = sel.backend
			if !sel.opts.IsZero() {
				s.Options[h] = sel.opts
			}
		}
		if sel.isDefault {
			if defOwner != "" {
				log.Warn("default route claimed by several resources, using the oldest", "used", defOwner, "ignored", d.ID)
				continue
			}
			defOwner, s.Default, s.DefaultOptions = d.ID, sel.backend, sel.opts
		}
	}
	return s
}
