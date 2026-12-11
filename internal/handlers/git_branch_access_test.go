package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// "Resolve conflicts" asks before merging an MR into its target locally:
// GitLab says protected + can_push for the token's user (the branch name is
// one escaped path segment); GitHub says only protected (canPush null).
func TestBranchAccess(t *testing.T) {
	var paths []string
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		paths = append(paths, p)
		switch p {
		case "/api/v4/projects/team%2Fapp/repository/branches/test":
			_, _ = w.Write([]byte(`{"name":"test","protected":true,"can_push":false}`))
		case "/api/v4/projects/team%2Fapp/repository/branches/feature%2Fx":
			_, _ = w.Write([]byte(`{"name":"feature/x","protected":false,"can_push":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Branch Not Found"}`))
		}
	}))
	defer gl.Close()
	h := mrRig(t, gl, "read")

	code, out := callMR(h.BranchAccess, "owner", "GET", "project=team/app&branch=test", nil)
	if d := data(out); code != 200 || d["protected"] != true || d["canPush"] != false {
		t.Fatalf("protected test: %d %v", code, out)
	}
	code, out = callMR(h.BranchAccess, "u2", "GET", "project=team/app&branch=feature/x", nil) // a read grant is enough
	if d := data(out); code != 200 || d["protected"] != false || d["canPush"] != true {
		t.Fatalf("feature/x: %d %v (paths %v)", code, out, paths)
	}
	if code, _ := callMR(h.BranchAccess, "owner", "GET", "project=team/app&branch=gone", nil); code != http.StatusBadGateway {
		t.Fatalf("a missing branch must fail: %d", code)
	}
	for _, q := range []string{"project=team/app", "project=team/app&branch=-x", "branch=test"} {
		if code, _ := callMR(h.BranchAccess, "owner", "GET", q, nil); code != http.StatusBadRequest {
			t.Fatalf("%s must 400, got %d", q, code)
		}
	}
	if code, _ := callMR(h.BranchAccess, "stranger", "GET", "project=team/app&branch=test", nil); code/100 == 2 {
		t.Fatal("a user without access to the connection must be refused")
	}
	for _, p := range paths {
		if strings.Contains(p, "/branches/feature/x") {
			t.Fatalf("branch must be one escaped segment: %s", p)
		}
	}

	ghRepoCache.Range(func(k, _ any) bool { ghRepoCache.Delete(k); return true })
	gh, _, call := githubRig(t)
	code, out = call("GET", "/x", "project=acme/api&branch=release/v1", gh.BranchAccess)
	if d := data(out); code != 200 || d["protected"] != true || d["canPush"] != nil {
		t.Fatalf("github: %d %v", code, out)
	}
}
