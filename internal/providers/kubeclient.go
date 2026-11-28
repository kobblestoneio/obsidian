package providers

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// KubeClient talks to the Kubernetes API over plain HTTP, with the pod's service account. It covers what the
// providers need, GET of lists and watches, without a client library.
type KubeClient struct {
	// Server, Client and Token are filled by InCluster; tests set them directly.
	Server string
	Client *http.Client
	Token  func() (string, error)
	// Namespace is the pod's own namespace, from the service account (empty outside a cluster).
	Namespace string
}

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// InCluster configures the client from the pod's service account.
func (c *KubeClient) InCluster() error {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return errors.New("not running in a Kubernetes cluster (KUBERNETES_SERVICE_HOST is not set)")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return fmt.Errorf("%w (is automountServiceAccountToken enabled?)", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("no certificates in the service account's ca.crt")
	}
	if ns, err := os.ReadFile(serviceAccountDir + "/namespace"); err == nil {
		c.Namespace = strings.TrimSpace(string(ns))
	}
	c.Server = "https://" + net.JoinHostPort(host, port)
	c.Client = &http.Client{Transport: &http.Transport{
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		ResponseHeaderTimeout: 30 * time.Second,
	}}
	// Bound service account tokens rotate, so read the token for every request.
	c.Token = func() (string, error) {
		b, err := os.ReadFile(serviceAccountDir + "/token")
		return strings.TrimSpace(string(b)), err
	}
	return nil
}

var errWatchExpired = errors.New("watch expired")

// get requests path and passes the body to read. 410 Gone becomes errWatchExpired.
func (c *KubeClient) get(ctx context.Context, path string, q url.Values, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Server+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != nil {
		token, err := c.Token()
		if err != nil {
			return fmt.Errorf("service account token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusGone:
		return errWatchExpired
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("forbidden: the service account needs get, list and watch on %s", path)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("not found: %s (is the resource's CRD installed?)", path)
	case resp.StatusCode != http.StatusOK:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return read(resp.Body)
}
