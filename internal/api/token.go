package api

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// TokenSource returns the token the API requires. An error rejects the request (fail closed).
type TokenSource func() (string, error)

// StaticToken returns a fixed token.
func StaticToken(token string) TokenSource {
	return func() (string, error) { return token, nil }
}

// FileToken reads the token from a file, trimmed of surrounding whitespace, and reads it again when the
// file changes. That suits a mounted Kubernetes Secret, which is updated in place: a rotated token takes
// effect without a restart.
func FileToken(path string) (TokenSource, error) {
	f := &fileToken{path: path}
	if _, err := f.get(); err != nil {
		return nil, err
	}
	return f.get, nil
}

type fileToken struct {
	path string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	token   string
}

func (f *fileToken) get() (string, error) {
	// Stat follows symlinks, so Secret updates (an atomic symlink swap) change the result.
	info, err := os.Stat(f.path)
	if err != nil {
		return "", fmt.Errorf("api token file: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && info.ModTime().Equal(f.modTime) && info.Size() == f.size {
		return f.token, nil
	}
	b, err := os.ReadFile(f.path)
	if err != nil {
		return "", fmt.Errorf("api token file: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", errors.New("api token file is empty")
	}
	f.token, f.modTime, f.size = token, info.ModTime(), info.Size()
	return token, nil
}
