package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DockerProvider routes to running containers labeled for this instance, with the same keys as the
// Kubernetes provider:
//
//	services:
//	  srv1:
//	    image: itzg/minecraft-server
//	    labels:
//	      public.obsidian.kobblestone.io/hostnames: srv1.example.com
//
// The backend is the container's address on Network (or on its only network), at the port from the port label
// or 25565. Obsidian has to be attached to that network too.
type DockerProvider struct {
	ProviderName string
	// Instance selects the labels to read: "<instance>.obsidian.kobblestone.io/...".
	Instance string
	// Socket is the Docker Engine socket; default /var/run/docker.sock.
	Socket string
	// Network to reach containers on; required when containers are on several networks.
	Network string
	Log     *slog.Logger
}

func (p *DockerProvider) Name() string { return nameOr(p.ProviderName, TypeDocker) }
func (p *DockerProvider) Type() string { return TypeDocker }

func (p *DockerProvider) Run(ctx context.Context, update func(State)) error {
	if err := ValidateInstance(p.Instance); err != nil {
		return err
	}
	socket := p.Socket
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}

	// Containers change rarely, so the provider lists them again after every relevant event, and also every
	// minute in case an event was missed while the event stream reconnected.
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	go p.events(ctx, client, notify)

	notify()
	resync := time.NewTicker(time.Minute)
	defer resync.Stop()
	var lastErr string
	var last *State
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-resync.C:
		}
		list, err := p.list(ctx, client)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if err.Error() != lastErr {
				lastErr = err.Error()
				p.log().Error("listing containers failed, keeping the last good state", "error", err)
			}
			continue
		}
		lastErr = ""
		if s := discoveredState(p.Instance, list, p.log()); last == nil || !sameRoutes(*last, s) {
			last = &s
			update(s)
		}
	}
}

type dockerContainer struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	Created         int64             `json:"Created"`
	Labels          map[string]string `json:"Labels"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress         string `json:"IPAddress"`
			GlobalIPv6Address string `json:"GlobalIPv6Address"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (p *DockerProvider) list(ctx context.Context, client *http.Client) ([]Discovered, error) {
	// Only running containers carrying a key for this instance. Docker can't filter by key prefix, so ask for
	// the two keys that mark a container: hostnames or default.
	var all []dockerContainer
	for _, key := range []string{KeyHostnames, KeyDefault} {
		filters, _ := json.Marshal(map[string][]string{"label": {Key(p.Instance, key)}, "status": {"running"}})
		var page []dockerContainer
		err := dockerGet(ctx, client, "/containers/json?filters="+url.QueryEscape(string(filters)), func(r io.Reader) error {
			return json.NewDecoder(r).Decode(&page)
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
	}

	seen := map[string]bool{}
	var list []Discovered
	for _, c := range all {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		name := strings.TrimPrefix(firstOr(c.Names, c.ID), "/")
		host, err := p.address(c)
		if err != nil {
			p.log().Warn("ignoring container", "container", name, "error", err)
			continue
		}
		list = append(list, Discovered{
			ID:      name,
			Created: time.Unix(c.Created, 0),
			Host:    host,
			Keys:    c.Labels,
		})
	}
	return list, nil
}

func (p *DockerProvider) address(c dockerContainer) (string, error) {
	nets := c.NetworkSettings.Networks
	pick := func(n string) (string, error) {
		s, ok := nets[n]
		if !ok {
			return "", fmt.Errorf("not on network %q", n)
		}
		if s.IPAddress != "" {
			return s.IPAddress, nil
		}
		if s.GlobalIPv6Address != "" {
			return s.GlobalIPv6Address, nil
		}
		return "", fmt.Errorf("no address on network %q", n)
	}
	if p.Network != "" {
		return pick(p.Network)
	}
	if len(nets) == 1 {
		for n := range nets {
			return pick(n)
		}
	}
	return "", fmt.Errorf("on %d networks: set the Docker network to use", len(nets))
}

// events calls notify for every container start, stop or label change, reconnecting when the stream ends.
func (p *DockerProvider) events(ctx context.Context, client *http.Client, notify func()) {
	filters, _ := json.Marshal(map[string][]string{
		"type":  {"container"},
		"event": {"start", "die", "stop", "destroy", "rename", "update", "connect", "disconnect"},
	})
	for ctx.Err() == nil {
		err := dockerGet(ctx, client, "/events?filters="+url.QueryEscape(string(filters)), func(r io.Reader) error {
			dec := json.NewDecoder(r)
			for {
				var ev json.RawMessage
				if err := dec.Decode(&ev); err != nil {
					return err
				}
				notify()
			}
		})
		if ctx.Err() != nil {
			return
		}
		p.log().Warn("docker event stream ended, reconnecting", "error", err)
		notify() // something may have changed while disconnected
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}
	}
}

func dockerGet(ctx context.Context, client *http.Client, path string, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("docker %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return read(resp.Body)
}

func firstOr(list []string, fallback string) string {
	if len(list) > 0 {
		return list[0]
	}
	return fallback
}

func (p *DockerProvider) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}
