package launcher

import "testing"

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
