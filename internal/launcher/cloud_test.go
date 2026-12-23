package launcher

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCloudSessionID(t *testing.T) {
	cases := map[string]string{
		"/home/u/Developer/homelab/.claude/worktrees/bridge-cse_01WUnYfezU43RCPJg2NoMbDp": "session_01WUnYfezU43RCPJg2NoMbDp",
		"/Users/u/Developer/loop/.claude/worktrees/bridge-cse-01WUnYff2qBm1igSq2GEXSFj":   "session_01WUnYff2qBm1igSq2GEXSFj",
		"/home/u/Developer/homelab":                             "",
		"/home/u/Developer/homelab/.claude/worktrees/feature-x": "",
		"/home/u/bridge-cse_01WUnYfezU43RCPJg2NoMbDp":           "",
	}
	for cwd, want := range cases {
		if got := cloudSessionID(cwd); got != want {
			t.Errorf("cloudSessionID(%q) = %q, want %q", cwd, got, want)
		}
	}
}

func TestBridgeSessionFromTranscript(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "s.jsonl")
	lines := `{"cwd":"/Users/u/Developer/nxnative/.claude/worktrees/bridge-cse_01WUnYfhYUCnvsYLnPbhF7LZ","type":"user"}
{"cwd":"/Users/u","type":"user"}
`
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	id, wt := bridgeSession("/Users/u", transcript)
	if id != "session_01WUnYfhYUCnvsYLnPbhF7LZ" || wt != "/Users/u/Developer/nxnative/.claude/worktrees/bridge-cse_01WUnYfhYUCnvsYLnPbhF7LZ" {
		t.Fatalf("got %q %q", id, wt)
	}
	if id, _ := bridgeSession("/Users/u", filepath.Join(dir, "missing.jsonl")); id != "" {
		t.Fatalf("missing transcript gave %q", id)
	}
}

func TestEnsureWorktreeRecreates(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(root, ".claude", "worktrees", "bridge-cse_01ABC")
	if got, err := ensureWorktree(wt); err != nil || got != wt {
		t.Fatal(got, err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		t.Fatalf("worktree not created: %v", err)
	}
	if got, err := ensureWorktree(wt); err != nil || got != wt { // already there
		t.Fatal(got, err)
	}
	run("worktree", "remove", wt) // archive deleted the folder, branch kept
	if got, err := ensureWorktree(wt); err != nil || got != wt {
		t.Fatalf("recreate on existing branch: %v %v", got, err)
	}
	// The branch checked out under another spelling of the folder: reuse that worktree.
	other := filepath.Join(root, ".claude", "worktrees", "bridge-cse-01ABC")
	run("worktree", "move", wt, other)
	if got, err := ensureWorktree(wt); err != nil || got != other {
		t.Fatalf("reuse moved worktree: got %q, %v", got, err)
	}
	if _, err := ensureWorktree(filepath.Join(root, "elsewhere")); err == nil {
		t.Fatal("expected error for a non-worktree path")
	}
}
