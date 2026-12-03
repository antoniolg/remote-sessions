// Package launcher resumes Claude Code sessions with Remote Control inside pseudo-terminals.
// `claude --bg` does not bring Remote Control up, so each session runs interactively in a PTY
// owned by this process (ConPTY on Windows).
package launcher

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/antoniolg/remote-sessions/internal/transcripts"
	"github.com/aymanbagabas/go-pty"
)

const (
	screenKeep = 16 << 10
	cols       = 200
	rows       = 50
)

// ErrTimeout means the session started but Remote Control did not publish its URL in time.
var ErrTimeout = errors.New("timeout")

// Managed is a session this server started.
type Managed struct {
	SessionID string
	URL       string
	Started   time.Time
	pty       pty.Pty
	cmd       *pty.Cmd
	screen    *ring
	done      chan struct{}
}

// Screen returns the latest terminal output, useful to explain a failure.
func (m *Managed) Screen() string {
	return m.screen.String()
}

type Launcher struct {
	ClaudeBin string
	Timeout   time.Duration
	mu        sync.Mutex
	sessions  map[string]*Managed
	starting  map[string]chan struct{}
}

func New(claudeBin string) *Launcher {
	return &Launcher{ClaudeBin: claudeBin, Timeout: 45 * time.Second, sessions: map[string]*Managed{}, starting: map[string]chan struct{}{}}
}

// Get returns a running session started by this server.
func (l *Launcher) Get(sessionID string) (*Managed, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.sessions[sessionID]
	return m, ok
}

// Busy reports whether any session is running or starting, so an update can wait for them.
func (l *Launcher) Busy() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.sessions) > 0 || len(l.starting) > 0
}

// Options change how a session is started.
type Options struct {
	// TrustFolder answers "yes" if Claude Code asks whether to trust the session's folder.
	TrustFolder bool
}

// Start resumes the session with Remote Control and waits for its claude.ai URL.
// Concurrent calls for the same session wait for the first one.
func (l *Launcher) Start(ctx context.Context, sessionID, transcript, cwd, title string, opts Options) (*Managed, error) {
	l.mu.Lock()
	if m, ok := l.sessions[sessionID]; ok {
		if m.URL != "" {
			l.mu.Unlock()
			return m, nil
		}
		// A previous attempt is still running without a URL: start over instead of running two.
		l.mu.Unlock()
		l.Stop(sessionID)
		l.mu.Lock()
	}
	if wait, ok := l.starting[sessionID]; ok {
		l.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if m, ok := l.Get(sessionID); ok && m.URL != "" {
			return m, nil
		}
		return nil, errors.New("could not start Remote Control")
	}
	wait := make(chan struct{})
	l.starting[sessionID] = wait
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.starting, sessionID)
		l.mu.Unlock()
		close(wait)
	}()
	// A session the Claude app started in its own worktree reattaches to its claude.ai session in
	// that worktree, so the app keeps it under its folder: `--resume --remote-control` would publish
	// it as a new session with no folder. Archiving in the app can delete the worktree, so it is
	// recreated first. If that fails (or the claude.ai session is gone), resume as before.
	if id, dir := bridgeSession(cwd, transcript); id != "" {
		if dir, err := ensureWorktree(dir); err != nil {
			log.Printf("remote-control %s: recreate worktree %s: %v", sessionID, dir, err)
		} else {
			m, err := l.run(sessionID, filepath.Dir(transcript), dir, opts, "remote-control", "--session-id", id)
			if err == nil || errors.Is(err, ErrTrustRequired) || errors.Is(err, ErrFolderAccess) {
				return m, err
			}
			log.Printf("remote-control %s: reattach %s failed, resuming instead: %v", sessionID, id, err)
			l.mu.Lock()
			if l.sessions[sessionID] == m {
				delete(l.sessions, sessionID)
			}
			l.mu.Unlock()
		}
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		cwd, _ = os.UserHomeDir()
	}
	return l.run(sessionID, filepath.Dir(transcript), cwd, opts, "--resume", sessionID, "--remote-control", title)
}

// bridgeWorktree matches the worktree the Claude app creates for a Remote Control session
// (".claude/worktrees/bridge-cse_<id>"), where <id> is the session's claude.ai id.
var bridgeWorktree = regexp.MustCompile(`^bridge-cse[_-]([A-Za-z0-9]+)$`)

// cloudSessionID returns the claude.ai id ("session_…") of a session the Claude app started in
// its own worktree, or "" for any other folder.
func cloudSessionID(cwd string) string {
	m := bridgeWorktree.FindStringSubmatch(filepath.Base(cwd))
	if m == nil || filepath.Base(filepath.Dir(cwd)) != "worktrees" {
		return ""
	}
	return "session_" + m[1]
}

// bridgeCwd finds an app worktree among the folders a transcript was written from.
var bridgeCwd = regexp.MustCompile(`"cwd":("[^"]*[/\\]\.claude[/\\]worktrees[/\\]bridge-cse[_-][A-Za-z0-9]+")`)

// bridgeSession returns the claude.ai id and worktree of a session the Claude app started in its
// own worktree: cwd itself, or else the latest such folder in the transcript (a resume after the
// worktree was deleted moves the session to another folder).
func bridgeSession(cwd, transcript string) (id, dir string) {
	if id := cloudSessionID(cwd); id != "" {
		return id, cwd
	}
	data, err := os.ReadFile(transcript)
	if err != nil {
		return "", ""
	}
	matches := bridgeCwd.FindAllSubmatch(data, -1)
	if len(matches) == 0 {
		return "", ""
	}
	var path string
	if json.Unmarshal(matches[len(matches)-1][1], &path) != nil {
		return "", ""
	}
	return cloudSessionID(path), path
}

// ensureWorktree returns the worktree to reattach in: dir itself, the worktree that already has its
// branch checked out under another path, or dir recreated (archiving can delete it) on its old
// branch if it survived or on a new one from the repository's HEAD.
func ensureWorktree(dir string) (string, error) {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir, nil
	}
	worktrees := filepath.Dir(dir)
	root := filepath.Dir(filepath.Dir(worktrees))
	if filepath.Base(worktrees) != "worktrees" || filepath.Base(filepath.Dir(worktrees)) != ".claude" {
		return "", fmt.Errorf("not an app worktree: %s", dir)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "", fmt.Errorf("repository %s is gone", root)
	}
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	_, _ = git("worktree", "prune")
	branch := "worktree-" + filepath.Base(dir)
	if list, err := git("worktree", "list", "--porcelain"); err == nil {
		path := ""
		for _, line := range strings.Split(list, "\n") {
			if p, ok := strings.CutPrefix(line, "worktree "); ok {
				path = p
			} else if line == "branch refs/heads/"+branch && path != "" {
				return path, nil
			}
		}
	}
	if _, err := git("rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		_, err := git("worktree", "add", dir, branch)
		return dir, err
	}
	_, err := git("worktree", "add", "-b", branch, dir, "HEAD")
	return dir, err
}

// Create starts a new session in cwd with Remote Control and waits for its claude.ai URL.
// transcriptDir is where Claude Code will write its transcript (see transcripts.ProjectDir).
func (l *Launcher) Create(cwd, transcriptDir, title string, opts Options) (*Managed, error) {
	sessionID, err := newSessionID()
	if err != nil {
		return nil, err
	}
	args := []string{"--session-id", sessionID, "--remote-control"}
	if title != "" {
		args = append(args, title)
	}
	return l.run(sessionID, transcriptDir, cwd, opts, args...)
}

// Fork starts a copy of a session (its whole history under a new id) with Remote Control, for
// sessions open elsewhere on the computer: running a second process on the same session would mix
// both histories in one transcript, while the copy leaves the original untouched.
func (l *Launcher) Fork(sourceID, transcript, cwd, title string, opts Options) (*Managed, error) {
	sessionID, err := newSessionID()
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		cwd, _ = os.UserHomeDir()
	}
	args := []string{"--resume", sourceID, "--fork-session", "--session-id", sessionID, "--remote-control"}
	if title != "" {
		args = append(args, title)
	}
	return l.run(sessionID, filepath.Dir(transcript), cwd, opts, args...)
}

func (l *Launcher) run(sessionID, dir, cwd string, opts Options, args ...string) (*Managed, error) {
	offsets := snapshotOffsets(dir)
	if !canOpen(cwd, 3*time.Second) {
		return nil, ErrFolderAccess
	}
	terminal, err := pty.New()
	if err != nil {
		return nil, err
	}
	_ = terminal.Resize(cols, rows)
	cmd := terminal.Command(l.ClaudeBin, args...)
	cmd.Dir = cwd
	cmd.Env = childEnv()
	if err := cmd.Start(); err != nil {
		terminal.Close()
		return nil, err
	}
	m := &Managed{SessionID: sessionID, Started: time.Now(), pty: terminal, cmd: cmd, screen: newRing(screenKeep), done: make(chan struct{})}
	// The TUI blocks if nobody reads its output or answers its terminal queries.
	go answerQueries(terminal, m.screen, cols, rows)
	go func() {
		_ = cmd.Wait()
		terminal.Close()
		close(m.done)
		l.mu.Lock()
		if l.sessions[sessionID] == m {
			delete(l.sessions, sessionID)
		}
		l.mu.Unlock()
	}()
	l.mu.Lock()
	l.sessions[sessionID] = m
	l.mu.Unlock()

	url, err := l.watch(m, dir, offsets, opts)
	if err != nil {
		// Don't leave a stuck session behind: the next tap starts a fresh one.
		_ = m.cmd.Process.Kill()
		return m, err
	}
	l.mu.Lock()
	m.URL = url
	l.mu.Unlock()
	return m, nil
}

// watch answers Claude Code's startup questions and returns the Remote Control URL, read from
// the terminal or, failing that, from the bridge record in the transcript.
func (l *Launcher) watch(m *Managed, dir string, offsets map[string]int64, opts Options) (string, error) {
	deadline := time.Now().Add(l.Timeout)
	seen := 0           // output already handled
	var waiting prompt  // question shown and not answered by us
	var since time.Time // when it appeared
	for time.Now().Before(deadline) {
		if url := remoteURL.FindString(m.screen.Raw()); url != "" {
			return url, nil
		}
		if bridge := newBridge(dir, offsets, m.Started); bridge != "" {
			return transcripts.BridgeURL(bridge), nil
		}
		text, offset := m.screen.Since(seen)
		switch found := detectPrompt(text); found {
		case trustPrompt:
			if !opts.TrustFolder {
				return "", ErrTrustRequired
			}
			_, _ = m.pty.Write([]byte(keyDown + keyEnter)) // "Yes, I trust this folder"
			seen, waiting = offset, noPrompt
		case browserPrompt:
			_, _ = m.pty.Write([]byte(keyEscape)) // keep browser tools off
			seen, waiting = offset, noPrompt
		case unknownPrompt:
			if waiting != unknownPrompt {
				waiting, since = unknownPrompt, time.Now()
			} else if time.Since(since) > 5*time.Second {
				return "", &PromptError{Text: strings.Join(strings.Fields(text), " ")}
			}
		}
		select {
		case <-m.done:
			return "", errors.New("Claude Code exited while starting the session")
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", ErrTimeout
}

// Stop ends a session this server started.
func (l *Launcher) Stop(sessionID string) bool {
	m, ok := l.Get(sessionID)
	if !ok {
		return false
	}
	_ = m.cmd.Process.Kill()
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
	}
	return true
}

// StopAll ends every managed session (on shutdown).
func (l *Launcher) StopAll() {
	l.mu.Lock()
	ids := make([]string, 0, len(l.sessions))
	for id := range l.sessions {
		ids = append(ids, id)
	}
	l.mu.Unlock()
	for _, id := range ids {
		l.Stop(id)
	}
}

// newSessionID returns a random version 4 UUID, the format Claude Code expects in --session-id.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func snapshotOffsets(dir string) map[string]int64 {
	offsets := map[string]int64{}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".jsonl") {
			if info, err := entry.Info(); err == nil {
				offsets[filepath.Join(dir, entry.Name())] = info.Size()
			}
		}
	}
	return offsets
}

// newBridge looks for a bridge-session record appended to any transcript in dir since the launch.
// Resuming can fork into a new transcript, so the whole project directory is watched.
func newBridge(dir string, offsets map[string]int64, since time.Time) string {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil || info.ModTime().Before(since.Add(-time.Second)) || info.Size() <= offsets[path] {
			continue
		}
		data, err := readFrom(path, offsets[path])
		if err != nil {
			continue
		}
		found := ""
		for _, line := range bytes.Split(data, []byte("\n")) {
			if !bytes.Contains(line, []byte(`"bridge-session"`)) {
				continue
			}
			var r struct {
				BridgeSessionID string `json:"bridgeSessionId"`
			}
			if json.Unmarshal(line, &r) == nil && r.BridgeSessionID != "" {
				found = r.BridgeSessionID
			}
		}
		if found != "" {
			return found
		}
	}
	return ""
}

func readFrom(path string, offset int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}
