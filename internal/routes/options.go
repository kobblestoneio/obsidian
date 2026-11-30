package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrInvalidOptions wraps every validation error of route options.
var ErrInvalidOptions = errors.New("invalid route options")

// Wake defaults and limits.
const (
	// DefaultHold is how long a login waits for a sleeping server by default: below the ~30 s after which
	// Minecraft clients give up on a login.
	DefaultHold = 25 * time.Second
	// MaxHold bounds Wake.Hold. HAProxy's inspect-delay is sized for it, so it cannot change at runtime.
	MaxHold = 60 * time.Second
	// DefaultOfflineMOTD is shown in the server list while the server of a route with the wake option is not up,
	// when neither the route nor --offline-motd sets a text. Routes without the wake option show none by default.
	DefaultOfflineMOTD = "Sleeping, join to wake it up"
	// DefaultMessage disconnects players whose server did not start within the hold time.
	DefaultMessage = "The server is starting, join again in a moment"
	// MaxText bounds the texts, in characters.
	MaxText = 256
)

// Options are optional settings of a route (or the default route).
type Options struct {
	// Sleep sends route.idle webhook events when the route had no players for a while.
	Sleep *Sleep `json:"sleep,omitempty"`
	// Wake holds players while the route's server is down and sends route.wake webhook events.
	Wake *Wake `json:"wake,omitempty"`
	// OfflineMOTD is shown in the server list while the route's server is not up: down, or still starting after a
	// wake. Empty means --offline-motd; without that, routes with the wake option show DefaultOfflineMOTD and
	// others pass server list pings on as usual.
	OfflineMOTD string `json:"offline_motd,omitempty"`
}

// Sleep configures idle detection: Obsidian counts the players connected through the route.
type Sleep struct {
	// After is how long the route has to be without players before route.idle is sent.
	After Duration `json:"after"`
}

// Wake configures what happens when a player connects while the route's server is down.
type Wake struct {
	// Hold is how long a login waits for the server to come up; 0 means DefaultHold.
	Hold Duration `json:"hold,omitempty"`
	// Message disconnects players when the server did not come up in time; empty means DefaultMessage.
	Message string `json:"message,omitempty"`
}

// ValidateText checks a text shown to players: valid UTF-8 of at most MaxText characters.
func ValidateText(name, s string) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxText {
		return fmt.Errorf("%w: %s must be valid UTF-8 of at most %d characters", ErrInvalidOptions, name, MaxText)
	}
	return nil
}

// IsZero reports whether no option is set.
func (o Options) IsZero() bool { return o.Sleep == nil && o.Wake == nil && o.OfflineMOTD == "" }

// Equal reports whether two options are the same (after Normalize).
func (o Options) Equal(p Options) bool {
	if (o.Sleep == nil) != (p.Sleep == nil) || (o.Wake == nil) != (p.Wake == nil) || o.OfflineMOTD != p.OfflineMOTD {
		return false
	}
	if o.Sleep != nil && *o.Sleep != *p.Sleep {
		return false
	}
	return o.Wake == nil || *o.Wake == *p.Wake
}

// Clone returns a deep copy.
func (o Options) Clone() Options {
	if o.Sleep != nil {
		s := *o.Sleep
		o.Sleep = &s
	}
	if o.Wake != nil {
		w := *o.Wake
		o.Wake = &w
	}
	return o
}

// Normalize fills in defaults and validates the options. It returns the normalized copy.
func (o Options) Normalize() (Options, error) {
	o = o.Clone()
	if o.Sleep != nil {
		if d := time.Duration(o.Sleep.After); d < time.Second || d > 30*24*time.Hour {
			return Options{}, fmt.Errorf("%w: sleep.after must be between 1s and 720h", ErrInvalidOptions)
		}
	}
	if w := o.Wake; w != nil {
		if w.Hold == 0 {
			w.Hold = Duration(DefaultHold)
		}
		if d := time.Duration(w.Hold); d < 0 || d > MaxHold {
			return Options{}, fmt.Errorf("%w: wake.hold must be between 0s and %s", ErrInvalidOptions, MaxHold)
		}
		w.Message = strings.TrimSpace(w.Message)
		if err := ValidateText("wake.message", w.Message); err != nil {
			return Options{}, err
		}
	}
	o.OfflineMOTD = strings.TrimSpace(o.OfflineMOTD)
	if err := ValidateText("offline_motd", o.OfflineMOTD); err != nil {
		return Options{}, err
	}
	return o, nil
}

// Duration is a time.Duration that is a string ("10s") in JSON.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("durations are strings such as \"10m\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}
