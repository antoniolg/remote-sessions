// Package cloud reads the titles the Claude app shows for Claude Code sessions. They live only on
// claude.ai, so they are fetched with the computer's own Claude Code login.
package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	sessionsURL = "https://api.anthropic.com/v1/code/sessions"
	refreshTTL  = time.Minute
	maxPages    = 20
)

// Titles caches claude.ai session titles by session id ("session_…").
type Titles struct {
	// Token returns the Claude Code OAuth access token; tests replace it.
	Token   func() (string, error)
	BaseURL string
	Client  *http.Client

	mu      sync.Mutex
	titles  map[string]string
	fetched time.Time
	failed  bool
}

func NewTitles() *Titles {
	return &Titles{Token: accessToken, BaseURL: sessionsURL, Client: &http.Client{Timeout: 10 * time.Second}}
}

// Refresh fetches the titles when the cache is older than a minute. Errors keep the old titles.
func (t *Titles) Refresh(ctx context.Context) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if time.Since(t.fetched) < refreshTTL {
		return
	}
	t.fetched = time.Now()
	titles, err := t.fetch(ctx)
	if err != nil {
		if !t.failed {
			log.Printf("claude.ai titles: %v", err)
		}
		t.failed = true
		return
	}
	t.failed = false
	t.titles = titles
}

// Title returns the cached claude.ai title of a session id ("session_…" or "cse_…"), or "".
func (t *Titles) Title(id string) string {
	if t == nil || id == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.titles[normalize(id)]
}

func normalize(id string) string {
	if rest, ok := strings.CutPrefix(id, "cse_"); ok {
		return "session_" + rest
	}
	return id
}

func (t *Titles) fetch(ctx context.Context) (map[string]string, error) {
	token, err := t.Token()
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	cursor := ""
	for page := 0; page < maxPages; page++ {
		u := t.BaseURL + "?limit=100"
		if cursor != "" {
			u += "&cursor=" + url.QueryEscape(cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		resp, err := t.Client.Do(req)
		if err != nil {
			return nil, err
		}
		var body struct {
			Data []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"data"`
			NextCursor string `json:"next_cursor"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GET sessions: %s", resp.Status)
		}
		if err != nil {
			return nil, err
		}
		for _, s := range body.Data {
			if s.Title != "" {
				titles[normalize(s.ID)] = s.Title
			}
		}
		if body.NextCursor == "" || len(body.Data) == 0 {
			break
		}
		cursor = body.NextCursor
	}
	return titles, nil
}

// accessToken reads Claude Code's login: ~/.claude/.credentials.json, or the macOS keychain.
func accessToken() (string, error) {
	var data []byte
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil && runtime.GOOS == "darwin" {
		data, err = exec.Command("security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
	}
	if err != nil {
		return "", fmt.Errorf("no Claude Code login: %w", err)
	}
	var creds struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &creds); err != nil {
		return "", err
	}
	if creds.OAuth.AccessToken == "" {
		return "", errors.New("no Claude Code login")
	}
	if creds.OAuth.ExpiresAt > 0 && time.UnixMilli(creds.OAuth.ExpiresAt).Before(time.Now()) {
		return "", errors.New("Claude Code login expired (it renews the next time Claude Code runs)")
	}
	return creds.OAuth.AccessToken, nil
}
