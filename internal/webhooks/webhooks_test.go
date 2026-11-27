package webhooks

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNormalizeDefaults(t *testing.T) {
	w := Webhook{ID: "stats", URL: "https://hooks.example.com/x"}
	if err := w.Normalize(); err != nil {
		t.Fatal(err)
	}
	if w.Format != FormatObsidian || !slices.Equal(w.Events, []string{"connection.closed", "connection.failed", "connection.opened"}) ||
		time.Duration(w.Timeout) != DefaultTimeout || w.Headers == nil {
		t.Errorf("defaults = %+v", w)
	}
	m := Webhook{ID: "m", URL: "http://x", Format: FormatMCRouter}
	if err := m.Normalize(); err != nil || !slices.Equal(m.Events, []string{"connect", "disconnect"}) {
		t.Errorf("mc-router defaults = %+v, %v", m, err)
	}
}

func TestNormalizeRejects(t *testing.T) {
	for _, w := range []Webhook{
		{ID: "Bad ID", URL: "http://x"},
		{ID: "a", URL: "ftp://x"},
		{ID: "a", URL: "http://"},
		{ID: "a", URL: "http://x", Format: "slack"},
		{ID: "a", URL: "http://x", Events: []string{"connect"}},                               // mc-router event, obsidian format
		{ID: "a", URL: "http://x", Format: FormatMCRouter, Events: []string{"route.created"}}, // the reverse
		{ID: "a", URL: "http://x", Headers: map[string]string{"Bad Header": "v"}},
		{ID: "a", URL: "http://x", Headers: map[string]string{"X": "line\nbreak"}},
		{ID: "a", URL: "http://x", Timeout: Duration(time.Hour)},
	} {
		if err := w.Normalize(); !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%+v) = %v, want ErrInvalid", w, err)
		}
	}
}

func TestStoreReplaceAllIsAllOrNothing(t *testing.T) {
	s := NewStore()
	if _, _, err := s.Set(Webhook{ID: "keep", URL: "http://x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceAll([]Webhook{{ID: "a", URL: "http://x"}, {ID: "b", URL: "nope"}}); err == nil {
		t.Fatal("invalid list accepted")
	}
	if _, err := s.ReplaceAll([]Webhook{{ID: "a", URL: "http://x"}, {ID: "a", URL: "http://y"}}); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if list := s.List(); len(list) != 1 || list[0].ID != "keep" {
		t.Errorf("store changed by a rejected replace: %+v", list)
	}
}

func TestRenderLuaQuotesEverything(t *testing.T) {
	out := string(RenderLua([]Webhook{{
		ID: "x", URL: `http://h/a"b\c`, Format: FormatObsidian, Events: []string{"connection.opened"},
		Headers: map[string]string{"X-Odd": "\"]] os.exit() --[[ ü"}, Timeout: Duration(1500 * time.Millisecond),
	}}))
	for _, want := range []string{
		`url = "http://h/a\"b\\c",`,
		`{ "x-odd", "\"]] os.exit() --[[ \195\188" },`,
		`["connection.opened"] = true,`,
		`timeout = 1500,`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered config is missing %s:\n%s", want, out)
		}
	}
}
