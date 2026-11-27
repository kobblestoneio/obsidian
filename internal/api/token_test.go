package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileTokenRotationAndFailClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	write := func(content string, mod time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-time.Hour)
	write("first\n", start)

	src, err := FileToken(path)
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ := newHandler(Options{Token: src})
	auth := func(token string) int {
		return do(t, h, "GET", "/api/v1/routes", "", "Authorization", "Bearer "+token).Code
	}
	if code := auth("first"); code != http.StatusOK {
		t.Fatalf("token from file (trailing newline trimmed) = %d", code)
	}

	// Rotation: the new token works without a restart, the old one no longer does.
	write("second", start.Add(time.Minute))
	if auth("second") != http.StatusOK || auth("first") != http.StatusUnauthorized {
		t.Error("rotated token not picked up")
	}

	// A missing or empty file rejects every request instead of disabling authentication.
	os.Remove(path)
	rec := do(t, h, "GET", "/api/v1/routes", "", "Authorization", "Bearer second")
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "token_unavailable" {
		t.Errorf("missing token file = %d %s", rec.Code, rec.Body)
	}
	write("  \n", start.Add(2*time.Minute))
	if code := auth(""); code != http.StatusServiceUnavailable {
		t.Errorf("empty token file = %d", code)
	}
	write("third", start.Add(3*time.Minute))
	if code := auth("third"); code != http.StatusOK {
		t.Errorf("restored token file = %d", code)
	}
}

func TestFileTokenMustExistAtStart(t *testing.T) {
	if _, err := FileToken(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing token file accepted at startup")
	}
}
