package handlers

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// The MR "Resolve conflicts" button, JetBrains way (merge the source into the
// target and push the target), replayed through the handlers the FE calls:
// fetch → checkout origin/test → catch up ff-only → merge origin/feature/x
// (no-ff, GitLab-style message) → resolve → continue → outgoing → push. The
// feature branch must stay free of test's own commits.
func TestResolveMRIntoTarget(t *testing.T) {
	g := newGitRig(t)
	commit := func(dir, file, body, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, dir, "add", ".")
		run(t, dir, "commit", "-q", "-m", msg)
		return run(t, dir, "rev-parse", "HEAD")
	}
	// Another developer: test gets two commits of its own (one touches the
	// line the feature changes), the feature branch one conflicting commit.
	run(t, g.other, "checkout", "-q", "-b", "test")
	testOnly := commit(g.other, "a.txt", "one\nTEST\nthree\n", "test: env change")
	commit(g.other, "env.txt", "env\n", "test: another")
	run(t, g.other, "push", "-q", "origin", "test")
	run(t, g.other, "checkout", "-q", "-b", "feature/x", "main")
	feat := commit(g.other, "a.txt", "one\nFEATURE\nthree\n", "feature work")
	run(t, g.other, "push", "-q", "origin", "feature/x")

	if code, body := g.call("POST", "/fetch", gin.H{"remote": "origin"}); code != 200 {
		t.Fatalf("fetch: %d %v", code, body)
	}
	if code, body := g.call("POST", "/checkout", gin.H{"ref": "origin/test"}); code != 200 {
		t.Fatalf("checkout: %d %v", code, body)
	}
	if b := run(t, g.work, "rev-parse", "--abbrev-ref", "HEAD"); b != "test" {
		t.Fatalf("on %q, want a local test branch", b)
	}
	if code, body := g.call("GET", "/outgoing?remote=origin&branch=test", nil); code != 200 || len(data(body)["commits"].([]any)) != 0 {
		t.Fatalf("a fresh test must have nothing outgoing: %d %v", code, body)
	}
	if code, body := g.call("POST", "/merge", gin.H{"ref": "origin/test", "mode": "ff-only"}); code != 200 || data(body)["ok"] != true {
		t.Fatalf("catch up: %d %v", code, body)
	}
	msg := "Merge branch 'feature/x' into 'test'"
	code, body := g.call("POST", "/merge", gin.H{"ref": "origin/feature/x", "mode": "no-ff", "message": msg})
	if code != 200 || data(body)["conflicts"] != true {
		t.Fatalf("merge must stop on the conflict: %d %v", code, body)
	}
	if err := os.WriteFile(filepath.Join(g.work, "a.txt"), []byte("one\nTEST+FEATURE\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, g.work, "add", "a.txt")
	if code, body := g.call("POST", "/operation", gin.H{"action": "continue"}); code != 200 {
		t.Fatalf("continue: %d %v", code, body)
	}
	if s := run(t, g.work, "log", "-1", "--format=%s"); s != msg {
		t.Fatalf("merge commit subject = %q, want %q", s, msg)
	}
	// Outgoing: the merge and the feature commit, none of test's own.
	_, body = g.call("GET", "/outgoing?remote=origin&branch=test", nil)
	if n := len(data(body)["commits"].([]any)); n != 2 {
		t.Fatalf("outgoing = %d commits, want 2 (merge + feature): %v", n, body)
	}
	if code, body := g.call("POST", "/push-to", gin.H{"remote": "origin"}); code != 200 {
		t.Fatalf("push test: %d %v", code, body)
	}
	if exec.Command("git", "-C", g.origin, "merge-base", "--is-ancestor", feat, "test").Run() != nil {
		t.Fatal("origin/test must contain the feature commit (GitLab then marks the MR merged)")
	}
	if exec.Command("git", "-C", g.origin, "merge-base", "--is-ancestor", testOnly, "feature/x").Run() == nil {
		t.Fatal("feature/x must not get test's commits")
	}
	if got := run(t, g.origin, "rev-parse", "feature/x"); got != feat {
		t.Fatalf("feature/x moved to %s", got)
	}

	// A protected target (GitLab's pre-receive answer): the push fails with
	// the remote's text intact and not as "rejected" (which offers Update),
	// so the dialog can say the branch is protected.
	commit(g.work, "next.txt", "n\n", "next change") // a fast-forward: the hook decides
	// Local test ahead of origin/test (not diverged): ff-only alone says
	// "Already up to date", so the FE checks outgoing first and stops.
	if _, body := g.call("GET", "/outgoing?remote=origin&branch=test", nil); len(data(body)["commits"].([]any)) < 1 {
		t.Fatalf("an unpushed commit must show as outgoing: %v", body)
	}
	if code, body := g.call("POST", "/merge", gin.H{"ref": "origin/test", "mode": "ff-only"}); code != 200 || data(body)["ok"] != true {
		t.Fatalf("ff-only on an ahead branch is a no-op: %d %v", code, body)
	}
	hook := filepath.Join(g.origin, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'GitLab: You are not allowed to push code to protected branches on this project.' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, body = g.call("POST", "/push-to", gin.H{"remote": "origin"})
	if code != http.StatusConflict || body["rejected"] == true || !strings.Contains(body["error"].(string), "protected branches") {
		t.Fatalf("protected push: %d %v", code, body)
	}

	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	// A local test that diverged from origin/test: the ff-only catch-up
	// refuses (the FE then stops instead of pushing stale commits).
	commit(g.other, "env.txt", "env2\n", "test: newer")
	run(t, g.other, "checkout", "-q", "test")
	run(t, g.other, "pull", "-q", "--no-rebase", "origin", "test")
	commit(g.other, "env.txt", "env3\n", "test: newest")
	run(t, g.other, "push", "-q", "origin", "test")
	commit(g.work, "local.txt", "x\n", "local only")
	g.call("POST", "/fetch", gin.H{"remote": "origin"})
	if code, body := g.call("POST", "/merge", gin.H{"ref": "origin/test", "mode": "ff-only"}); code != http.StatusConflict {
		t.Fatalf("diverged catch-up must 409: %d %v", code, body)
	}

	// A message is bounded.
	if code, _ := g.call("POST", "/merge", gin.H{"ref": "origin/test", "message": strings.Repeat("x", 2001)}); code != 400 {
		t.Fatal("an over-long message must be refused")
	}
}
