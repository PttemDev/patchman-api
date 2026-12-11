package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"testing"

	"github.com/gin-gonic/gin"
)

func terminalGet(t *testing.T, h gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	h(c)
	return w
}

func TestTerminalStatusHostedReportsNotDesktop(t *testing.T) {
	w := terminalGet(t, NewTerminalHandler(false).Status)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data["desktop"] != false {
		t.Fatalf("desktop = %v", body.Data["desktop"])
	}
	if _, ok := body.Data["shell"]; ok {
		t.Fatal("shell must be absent when hosted")
	}
}

func TestTerminalStatusEmbeddedReportsShellAndHome(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", tmp)
	w := terminalGet(t, NewTerminalHandler(true).Status)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data["desktop"] != true || body.Data["shell"] != "sh" || body.Data["home"] != tmp {
		t.Fatalf("data = %v", body.Data)
	}
}

func TestTerminalShellRefusesWhenNotEmbedded(t *testing.T) {
	w := terminalGet(t, NewTerminalHandler(false).Shell)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d", w.Code)
	}
}

func TestTerminalCommandPlainShell(t *testing.T) {
	t.Setenv("LANG", "tr_TR.UTF-8") // a locale is set: the env passes as is
	home := t.TempDir()
	cmd := terminalCommand("/bin/bash", home)
	if !reflect.DeepEqual(cmd.Args, []string{"/bin/bash", "-l"}) {
		t.Fatalf("args = %v", cmd.Args)
	}
	if cmd.Dir != home {
		t.Fatalf("dir = %q", cmd.Dir)
	}
	if want := append(os.Environ(), "TERM=xterm-256color"); !reflect.DeepEqual(cmd.Env, want) {
		t.Fatalf("env = %v", cmd.Env)
	}
}

// An app started from the Dock has no locale: the shell gets a UTF-8 one, or
// bash's readline mangles non-ASCII input (an em dash became Meta-b).
func TestTerminalCommandAddsUTF8Locale(t *testing.T) {
	for _, k := range []string{"LANG", "LC_ALL", "LC_CTYPE"} {
		t.Setenv(k, "")
	}
	cmd := terminalCommand("/bin/bash", t.TempDir())
	want := "LANG=C.UTF-8"
	if runtime.GOOS == "darwin" {
		want = "LANG=en_US.UTF-8"
	}
	if got := cmd.Env[len(cmd.Env)-1]; got != want {
		t.Fatalf("last env = %q, want %q", got, want)
	}
}

func TestLocaleEnv(t *testing.T) {
	cases := []struct {
		env  []string
		goos string
		want []string
	}{
		{nil, "darwin", []string{"LANG=en_US.UTF-8"}},
		{[]string{"HOME=/h", "LANG="}, "linux", []string{"LANG=C.UTF-8"}},
		{[]string{"LANG=tr_TR.UTF-8"}, "darwin", nil},
		{[]string{"LC_ALL=C"}, "darwin", nil}, // the person chose one: keep it
		{[]string{"LC_CTYPE=UTF-8"}, "darwin", nil},
	}
	for _, c := range cases {
		if got := localeEnv(c.env, c.goos); !reflect.DeepEqual(got, c.want) {
			t.Errorf("localeEnv(%v, %s) = %v, want %v", c.env, c.goos, got, c.want)
		}
	}
}
