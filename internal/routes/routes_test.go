package routes

import "testing"

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"Play.Example.com":  "play.example.com",
		"play.example.com.": "play.example.com",
		"mc_1.local":        "mc_1.local",
	} {
		got, err := NormalizeHost(in)
		if err != nil || got != want {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", ".", "a b", "a;b", "host\nadd map", "ex\u00e4mple.com"} {
		if _, err := NormalizeHost(in); err == nil {
			t.Errorf("NormalizeHost(%q) succeeded", in)
		}
	}
}

func TestNormalizeBackend(t *testing.T) {
	for in, want := range map[string]string{
		"mc":                   "mc:25565",
		"mc.ns.svc:25566":      "mc.ns.svc:25566",
		"10.0.0.1":             "10.0.0.1:25565",
		"[fd00::1]:25570":      "[fd00::1]:25570",
		"fd00::1":              "[fd00::1]:25565",
		"MC-Server.Default:80": "MC-Server.Default:80",
	} {
		got, err := NormalizeBackend(in)
		if err != nil || got != want {
			t.Errorf("NormalizeBackend(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "mc:0", "mc:70000", "mc:x", "a b:1", ":25565"} {
		if _, err := NormalizeBackend(in); err == nil {
			t.Errorf("NormalizeBackend(%q) succeeded", in)
		}
	}
}

func TestTableNotifiesOnChangeOnly(t *testing.T) {
	tb := NewTable()
	if err := tb.Set("a.example", "mc"); err != nil {
		t.Fatal(err)
	}
	<-tb.Changed()
	_ = tb.Set("A.example.", "mc:25565") // same route after normalization
	select {
	case <-tb.Changed():
		t.Fatal("unexpected change notification")
	default:
	}
	if !tb.Delete("a.example") || tb.Delete("a.example") {
		t.Fatal("Delete should report existence")
	}
}
