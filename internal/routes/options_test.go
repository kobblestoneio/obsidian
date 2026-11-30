package routes

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestOptionsNormalize(t *testing.T) {
	o, err := Options{Wake: &Wake{}, OfflineMOTD: "  Zzz  "}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if o.Wake.Hold != Duration(DefaultHold) || o.OfflineMOTD != "Zzz" || o.Wake.Message != "" {
		t.Errorf("normalized = %+v %+v", o, *o.Wake)
	}
	// An offline MOTD alone is an option too, without wake.
	if (Options{OfflineMOTD: "Down"}).IsZero() {
		t.Error("offline MOTD alone counts as no options")
	}
	for name, bad := range map[string]Options{
		"no after":   {Sleep: &Sleep{}},
		"long hold":  {Wake: &Wake{Hold: Duration(2 * MaxHold)}},
		"long motd":  {OfflineMOTD: strings.Repeat("x", 300)},
		"bad utf-8":  {Wake: &Wake{Message: "\xff"}},
		"neg hold":   {Wake: &Wake{Hold: Duration(-time.Second)}},
		"tiny after": {Sleep: &Sleep{After: Duration(time.Millisecond)}},
	} {
		if _, err := bad.Normalize(); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestTableOptions(t *testing.T) {
	tab := NewTable()
	var changes []Change
	tab.OnChange(func(c Change) { changes = append(changes, c) })
	watch := tab.Watch()

	sleep := Options{Sleep: &Sleep{After: Duration(time.Minute)}}
	if err := tab.SetRoute("SRV1.example.com", "10.0.0.5", sleep); err != nil {
		t.Fatal(err)
	}
	// Same backend and options: no change.
	if err := tab.SetRoute("srv1.example.com", "10.0.0.5:25565", sleep); err != nil {
		t.Fatal(err)
	}
	// Only the options change: "updated".
	if err := tab.SetRoute("srv1.example.com", "10.0.0.5", Options{Wake: &Wake{}}); err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[1].Action != "updated" {
		t.Fatalf("changes = %+v", changes)
	}
	select {
	case <-watch:
	default:
		t.Error("Watch channel not signalled")
	}
	if _, o, _ := tab.GetRoute("srv1.example.com"); o.Wake == nil || o.Sleep != nil {
		t.Errorf("options = %+v", o)
	}
	// Set without options clears them.
	_ = tab.Set("srv1.example.com", "10.0.0.5")
	if opts, _ := tab.Options(); len(opts) != 0 {
		t.Errorf("options after Set = %v", opts)
	}

	// ReplaceRoutes rejects invalid options and changes nothing.
	err := tab.ReplaceRoutes(map[string]string{"srv2.example.com": "10.0.0.6"},
		map[string]Options{"srv2.example.com": {Sleep: &Sleep{}}})
	if !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := tab.Get("srv1.example.com"); !ok {
		t.Error("failed ReplaceRoutes changed the table")
	}
	if err := tab.ReplaceRoutes(map[string]string{"srv2.example.com": "10.0.0.6"},
		map[string]Options{"srv2.example.com": sleep}); err != nil {
		t.Fatal(err)
	}
	if opts, _ := tab.Options(); opts["srv2.example.com"].Sleep == nil {
		t.Errorf("options = %v", opts)
	}

	// The default route: removing it removes its options.
	if err := tab.SetDefaultRoute("10.0.0.7", sleep); err != nil {
		t.Fatal(err)
	}
	if _, o := tab.GetDefault(); o.Sleep == nil {
		t.Error("default options missing")
	}
	_ = tab.SetDefault("")
	if b, o := tab.GetDefault(); b != "" || !o.IsZero() {
		t.Errorf("default after removal = %q %+v", b, o)
	}
}
