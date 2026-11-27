//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/api"
	"github.com/kobblestoneio/obsidian/internal/config"
)

// startHoldingBackend accepts connections and keeps them open until the test ends, like a game server.
func startHoldingBackend(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func (r *router) request(t *testing.T, method, path, body string, header ...string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, r.api+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (r *router) route(t *testing.T, host string) api.Route {
	t.Helper()
	code, body := r.request(t, "GET", "/api/v1/routes/"+host, "")
	if code != http.StatusOK {
		t.Fatalf("GET route %s = %d %s", host, code, body)
	}
	var route api.Route
	if err := json.Unmarshal(body, &route); err != nil {
		t.Fatal(err)
	}
	return route
}

// eventuallyStatus waits until the route's status matches.
func (r *router) eventuallyStatus(t *testing.T, host string, applied bool, connections int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := r.route(t, host).Status
		if st != nil && st.Applied == applied && st.Connections != nil && *st.Connections == connections {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status of %s = %+v, want applied=%v connections=%d", host, st, applied, connections)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestNativeAPI(t *testing.T) {
	hold := startHoldingBackend(t)
	echo := startBackend(t, "echo")
	r := startRouter(t, &config.Config{})

	// Create a route; HAProxy reports it applied, with no connections yet.
	if code, body := r.request(t, "PUT", "/api/v1/routes/survival.example", fmt.Sprintf(`{"backend":%q}`, hold)); code != http.StatusCreated {
		t.Fatalf("PUT route = %d %s", code, body)
	}
	r.eventuallyStatus(t, "survival.example", true, 0)

	// Two players connect and stay; the count follows them.
	var conns []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Write(handshake("survival.example", 25565, 2)); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	r.eventuallyStatus(t, "survival.example", true, 2)
	conns[0].Close()
	r.eventuallyStatus(t, "survival.example", true, 1)

	// Bulk replace: survival.example is kept, creative.example added; routing follows.
	code, body := r.request(t, "PUT", "/api/v1/routes", fmt.Sprintf(`{"routes":[
		{"hostname":"survival.example","backend":%q},
		{"hostname":"creative.example","backend":%q}]}`, hold, echo.addr))
	if code != http.StatusOK {
		t.Fatalf("PUT routes = %d %s", code, body)
	}
	r.eventually(t, "echo", handshake("creative.example", 25565, 2))
	r.eventuallyStatus(t, "creative.example", true, 0)

	// The default route counts its connections under its own key, whatever hostname players use.
	if code, body := r.request(t, "PUT", "/api/v1/default-route", fmt.Sprintf(`{"backend":%q}`, hold)); code != http.StatusCreated {
		t.Fatalf("PUT default = %d %s", code, body)
	}
	time.Sleep(200 * time.Millisecond)
	for _, host := range []string{"random-1.example", "random-2.example"} {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.Write(handshake(host, 25565, 2))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, body := r.request(t, "GET", "/api/v1/default-route", "")
		var def api.DefaultRoute
		_ = json.Unmarshal(body, &def)
		if def.Status != nil && def.Status.Applied && def.Status.Connections != nil && *def.Status.Connections == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("default route = %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	table, err := r.runtime().Connections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := table["random-1.example"]; ok {
		t.Errorf("unknown hostnames got their own entries: %v", table)
	}

	// Deleting a route stops routing to it.
	if code, _ := r.request(t, "DELETE", "/api/v1/routes/creative.example", ""); code != http.StatusNoContent {
		t.Errorf("DELETE = %d", code)
	}
	if code, _ := r.request(t, "DELETE", "/api/v1/default-route", ""); code != http.StatusNoContent {
		t.Errorf("DELETE default = %d", code)
	}
	r.eventually(t, "", handshake("creative.example", 25565, 2))
}

func TestAPIToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*config.Config{
		"flag": {APIToken: "s3cret"},
		"file": {APITokenFile: file},
	} {
		t.Run(name, func(t *testing.T) {
			token := cfg.APIToken
			if token == "" {
				token = "from-file"
			}
			r := startRouter(t, cfg)
			if code, _ := r.request(t, "GET", "/api/v1/routes", ""); code != http.StatusUnauthorized {
				t.Errorf("without token = %d", code)
			}
			if code, _ := r.request(t, "GET", "/api/v1/routes", "", "Authorization", "Bearer "+token); code != http.StatusOK {
				t.Errorf("with token = %d", code)
			}
			if code, _ := r.request(t, "GET", "/healthz", ""); code != http.StatusOK {
				t.Errorf("healthz without token = %d", code)
			}
		})
	}
}
