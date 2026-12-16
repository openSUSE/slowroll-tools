package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const playground = "home:u:Slowroll"

func TestGuard(t *testing.T) {
	cases := []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "/source/openSUSE:Slowroll/pkg", true},
		{"DELETE", "/source/home:u:Slowroll/pkg", true},
		{"DELETE", "/source/home:u:Slowroll:1/pkg?force=1&comment=x", true},
		{"POST", "/build/home:u:Slowroll:Build:1?cmd=rebuild", true},
		{"DELETE", "/source/openSUSE:Slowroll/pkg", false},
		{"PUT", "/source/openSUSE:Slowroll:Base:1/_meta", false},
		{"PATCH", "/source/openSUSE:Slowroll/pkg", false},
		// a prefix of the name is not a subproject
		{"DELETE", "/source/home:u:Slowrollx/pkg", false},
		// a release is judged by where it lands
		{"POST", "/source/openSUSE:Factory/pkg?cmd=release&target_project=home:u:Slowroll:1", true},
		{"POST", "/source/home:u:Slowroll:1/pkg?cmd=release&target_project=openSUSE:Slowroll", false},
		{"POST", "/source/x/pkg?cmd=release&target_project=home:u:Slowroll&target_project=openSUSE:Slowroll", false},
		{"POST", "/source/x/pkg?cmd=release&target%5Fproject=openSUSE:Slowroll", false},
		// and only a release is: nothing else gets past on a target it names
		{"DELETE", "/source/openSUSE:Slowroll/pkg?target_project=home:u:Slowroll", false},
		{"POST", "/source/openSUSE:Slowroll/pkg?cmd=copy&target_project=home:u:Slowroll", false},
		{"POST", "/source/openSUSE:Slowroll/pkg?cmd=release&cmd=copy&target_project=home:u:Slowroll", false},
		{"POST", "/source/home:u:Slowroll/pkg?cmd=release&target_project[]=openSUSE:Slowroll", false},
		// and a target outside is refused whatever the command and the path
		{"POST", "/source/home:u:Slowroll:1/pkg?cmd=branch&target_project=openSUSE:Slowroll", false},
		{"POST", "/source/home:u:Slowroll:1/pkg?cmd=release&cmd=release&target_project=openSUSE:Slowroll", false},
		{"POST", "/source/home:u:Slowroll:1/pkg?cmd=branch&target_project=home:u:Slowroll:2", true},
		{"POST", "/source/openSUSE:Factory/pkg?cmd=release&cmd=release&target_project=home:u:Slowroll:1", false},
		// the server decodes these, so we have to as well
		{"DELETE", "/source/home%3Au%3ASlowroll%3A1/pkg", true},
		{"DELETE", "/source/openSUSE%3ASlowroll/pkg", false},
		// what we cannot judge, we refuse
		{"DELETE", "/source/home:u:Slowroll/../openSUSE:Slowroll/pkg", false},
		{"DELETE", "/source/home:u:Slowroll/%2e%2e/openSUSE:Slowroll/pkg", false},
		{"DELETE", "/source//openSUSE:Slowroll/pkg", false},
		{"DELETE", "/source/home:u:Slowroll:x%2F..%2F..%2FopenSUSE:Slowroll/pkg", false},
		{"POST", "/source/home:u:Slowroll/pkg?cmd=x;target_project=openSUSE:Slowroll", false},
		{"POST", "/request?cmd=create", false},
	}
	for _, tc := range cases {
		u, err := url.Parse("https://api.example" + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		err = (&client{guard: playground}).checkGuard(tc.method, u)
		if (err == nil) != tc.allowed {
			t.Errorf("%s %s: allowed=%v, got %v", tc.method, tc.path, tc.allowed, err)
		}
		if err := (&client{}).checkGuard(tc.method, u); err != nil {
			t.Errorf("%s %s: refused without sloguard: %v", tc.method, tc.path, err)
		}
	}
}

func TestPlainHTTP(t *testing.T) {
	t.Setenv("NETRC", filepath.Join(t.TempDir(), "none"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for apiurl, want := range map[string]string{
		"https://api.example":     "https://api.example",
		"http://api.example":      "https://api.example", // what osc.sh makes of it with accelerate=1
		"http://api.example/":     "https://api.example",
		"http://127.0.0.1:40080":  "http://127.0.0.1:40080",
		"http://localhost:3000":   "http://localhost:3000",
		"http://[::1]:3000":       "http://[::1]:3000",
		"http://api.example:8080": "",
		"ftp://api.example":       "",
		"api.example":             "",
	} {
		c, err := newClient(apiurl, 1)
		got := ""
		if err == nil {
			got = c.base.String()
		}
		if got != want {
			t.Errorf("%s: talking to %q (%v), want %q", apiurl, got, err, want)
		}
	}
}

func TestNetrc(t *testing.T) {
	p := filepath.Join(t.TempDir(), "netrc")
	os.WriteFile(p, []byte("machine other login o password op\n"+
		"# machine api.example login old password oldpw\n"+
		"  #machine quoted login old password oldpw\n"+
		"machine api.example\n  login me\n  password secret\n"+
		"machine quoted login \"q u\" password \"a b\\\"c#d\" \n"+
		"machine hash login h password #1\n"+
		"default login anon password guest\n"), 0o600)
	for host, want := range map[string]string{
		"api.example": "me:secret", "other": "o:op", "elsewhere": "anon:guest",
		"quoted": `q u:a b"c#d`, "hash": "h:#1",
	} {
		if u, pw := netrcLookup(p, host); u+":"+pw != want {
			t.Errorf("%s: got %s:%s, want %s", host, u, pw, want)
		}
	}
	if u, _ := netrcLookup(filepath.Join(t.TempDir(), "missing"), "api.example"); u != "" {
		t.Errorf("missing netrc gave a login %q", u)
	}
}

// fakeOBS records what it is asked and answers with the request path.
type fakeOBS struct {
	*httptest.Server
	mu   sync.Mutex
	seen []*http.Request
	body []string
	hits map[string]int // requests per path

	offsite     *httptest.Server // the same host on another port
	offsiteSeen []http.Header
}

func newFakeOBS(t *testing.T) *fakeOBS {
	f := &fakeOBS{hits: map[string]int{}}
	retryWait = time.Millisecond
	f.offsite = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.offsiteSeen = append(f.offsiteSeen, r.Header)
		f.mu.Unlock()
		fmt.Fprintln(w, "<offsite>")
	}))
	t.Cleanup(f.offsite.Close)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, r)
		f.body = append(f.body, string(b))
		f.hits[r.URL.Path]++
		n := f.hits[r.URL.Path]
		f.mu.Unlock()
		if strings.Contains(r.URL.Path, "moved") {
			http.Redirect(w, r, "/source/openSUSE:Slowroll/pkg", http.StatusTemporaryRedirect)
			return
		}
		if strings.Contains(r.URL.Path, "offsite") {
			http.Redirect(w, r, f.offsite.URL+"/landed", http.StatusFound)
			return
		}
		if strings.Contains(r.URL.Path, "found") {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		// "flaky" recovers on the third try, "down" never does
		if strings.Contains(r.URL.Path, "down") || (strings.Contains(r.URL.Path, "flaky") && n < 3) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// the earlier a request is in a batch, the longer it takes
		if d := r.URL.Query().Get("delay"); d != "" {
			ms, _ := time.ParseDuration(d + "ms")
			time.Sleep(ms)
		}
		http.SetCookie(w, &http.Cookie{Name: "OBS_session", Value: "s3ss", MaxAge: 86400})
		if strings.Contains(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<status code=\"unknown_package\"/>")
			return
		}
		fmt.Fprintf(w, "<%s>\n", r.URL.Path)
	}))
	t.Cleanup(f.Close)
	t.Setenv("apiurl", f.URL)
	t.Setenv("sloguard", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	netrc := filepath.Join(t.TempDir(), "netrc")
	host := strings.Split(strings.TrimPrefix(f.URL, "http://"), ":")[0]
	os.WriteFile(netrc, []byte("machine "+host+" login me password secret\n"), 0o600)
	t.Setenv("NETRC", netrc)
	return f
}

func obsapi(stdin string, args ...string) (rc int, stdout, stderr string) {
	var o, e bytes.Buffer
	rc = run(args, strings.NewReader(stdin), &o, &e)
	return rc, o.String(), e.String()
}

func TestSingle(t *testing.T) {
	f := newFakeOBS(t)

	rc, out, errs := obsapi("", "source/prj/gtk+?expand=1")
	if rc != 0 || out != "</source/prj/gtk+>\n" || errs != "" {
		t.Fatalf("GET: rc=%d out=%q err=%q", rc, out, errs)
	}
	r := f.seen[0]
	if u, p, _ := r.BasicAuth(); r.Method != "GET" || u != "me" || p != "secret" ||
		r.Header.Get("Accept") != "application/xml" || r.URL.RawQuery != "expand=1" {
		t.Errorf("GET went out wrong: %s %s %v", r.Method, r.URL, r.Header)
	}

	// options after the path, as osc api takes them
	if rc, _, errs := obsapi("", "/source/prj/pkg?cmd=x", "-X", "post", "-d", "<a/>"); rc != 0 {
		t.Fatalf("POST: rc=%d err=%q", rc, errs)
	}
	if r := f.seen[1]; r.Method != "POST" || f.body[1] != "<a/>" ||
		!strings.HasPrefix(r.Header.Get("Content-Type"), "application/xml") {
		t.Errorf("POST went out wrong: %s %q %v", r.Method, f.body[1], r.Header)
	}
	// the session cookie from the first call came back from the jar
	if ck, err := f.seen[1].Cookie("OBS_session"); err != nil || ck.Value != "s3ss" {
		t.Errorf("second call carried no session cookie: %v", f.seen[1].Header)
	}

	// but it is this login's session: another one must not inherit it
	netrc := os.Getenv("NETRC")
	me, _ := os.ReadFile(netrc)
	os.WriteFile(netrc, bytes.Replace(me, []byte("login me"), []byte("login other"), 1), 0o600)
	obsapi("", "/about")
	if r := f.seen[len(f.seen)-1]; len(r.Cookies()) != 0 {
		t.Errorf("another login was sent the session cookie: %v", r.Header)
	} else if u, _, _ := r.BasicAuth(); u != "other" {
		t.Errorf("the request went out as %q", u)
	}
	os.WriteFile(netrc, me, 0o600)
	f.seen, f.body = nil, nil
	obsapi("", "/about")
	obsapi("", "/about")

	meta := filepath.Join(t.TempDir(), "meta")
	os.WriteFile(meta, []byte("<project/>"), 0o600)
	// a file is PUT unless told otherwise, as with osc api
	if rc, _, errs := obsapi("", "-T", meta, "/source/prj/_meta"); rc != 0 {
		t.Fatalf("PUT: rc=%d err=%q", rc, errs)
	}
	if r := f.seen[2]; r.Method != "PUT" || f.body[2] != "<project/>" {
		t.Errorf("PUT went out wrong: %s %q", r.Method, f.body[2])
	}

	rc, out, errs = obsapi("", "/source/prj/missing")
	if rc != exitFail || out != "" || !strings.Contains(errs, "unknown_package") ||
		!strings.Contains(errs, "404") {
		t.Errorf("404: rc=%d out=%q err=%q", rc, out, errs)
	}

	for _, bad := range [][]string{{}, {"a", "b"}, {"-d", "x", "-T", "y", "a"}, {"-P", "2", "a"}, {"batch", "-X", "POST"}, {"-d", "x", "a"}, {"-T", "", "a"}} {
		if rc, _, _ := obsapi("", bad...); rc != exitUsage {
			t.Errorf("%v: rc=%d, want a usage error", bad, rc)
		}
	}
}

func TestRetry(t *testing.T) {
	f := newFakeOBS(t)
	if rc, out, errs := obsapi("", "/flaky"); rc != 0 || out != "</flaky>\n" || errs != "" {
		t.Errorf("a server that recovers: rc=%d out=%q err=%q", rc, out, errs)
	}
	// osc retries whatever the method, and its callers have come to rely on it
	if rc, _, errs := obsapi("", "-X", "POST", "/flaky/diff"); rc != 0 {
		t.Errorf("POST to a server that recovers: rc=%d err=%q", rc, errs)
	}
	rc, _, errs := obsapi("", "/down")
	if rc != exitFail || !strings.Contains(errs, "503") {
		t.Errorf("a server that stays down: rc=%d err=%q", rc, errs)
	}
	if f.hits["/down"] != 1+retries {
		t.Errorf("asked %d times, want %d", f.hits["/down"], 1+retries)
	}
	if rc, _, _ := obsapi("", "/missing"); rc != exitFail || f.hits["/missing"] != 1 {
		t.Errorf("a 404 is final: rc=%d after %d requests", rc, f.hits["/missing"])
	}

	// nobody listening at all
	t.Setenv("apiurl", "http://127.0.0.1:1")
	if rc, _, errs := obsapi("", "/about"); rc != exitFail || !strings.Contains(errs, "refused") {
		t.Errorf("connection refused: rc=%d err=%q", rc, errs)
	}
}

func TestGuardSendsNothing(t *testing.T) {
	f := newFakeOBS(t)
	t.Setenv("sloguard", playground)
	rc, _, errs := obsapi("", "-X", "DELETE", "/source/openSUSE:Slowroll/pkg")
	if rc != exitGuard || !strings.Contains(errs, "GUARD: refusing to modify openSUSE:Slowroll") {
		t.Errorf("rc=%d err=%q", rc, errs)
	}
	if rc, _, errs := obsapi("", "-X", "DELETE", "/source/home:u:Slowroll:1/pkg"); rc != 0 {
		t.Errorf("playground delete refused: rc=%d err=%q", rc, errs)
	}
	if len(f.seen) != 1 || f.seen[0].URL.Path != "/source/home:u:Slowroll:1/pkg" {
		t.Errorf("server saw %d requests, want only the playground one", len(f.seen))
	}
}

func TestRedirect(t *testing.T) {
	f := newFakeOBS(t)
	t.Setenv("sloguard", playground)
	if rc, out, errs := obsapi("", "/source/prj/moved"); rc != 0 || out != "</source/openSUSE:Slowroll/pkg>\n" {
		t.Errorf("a GET follows: rc=%d out=%q err=%q", rc, out, errs)
	}
	// a redirect elsewhere gets neither the password nor the session, and Go
	// alone would only hold them back from another host name
	obsapi("", "/about") // so that there is a session cookie to lose
	if rc, out, errs := obsapi("", "/build/offsite"); rc != 0 || out != "<offsite>\n" {
		t.Errorf("a GET follows elsewhere: rc=%d out=%q err=%q", rc, out, errs)
	}
	if len(f.offsiteSeen) != 1 || f.offsiteSeen[0].Get("Authorization") != "" || f.offsiteSeen[0].Get("Cookie") != "" {
		t.Errorf("credentials followed the redirect: %v", f.offsiteSeen)
	}
	if r := f.seen[len(f.seen)-1]; r.Header.Get("Authorization") == "" || r.Header.Get("Cookie") == "" {
		t.Errorf("the request itself went out without them: %v", r.Header)
	}
	// a 307 would have the DELETE repeated at a place the guard never saw
	rc, _, errs := obsapi("", "-X", "DELETE", "/source/home:u:Slowroll:1/moved")
	if rc != exitFail || !strings.Contains(errs, "307") {
		t.Errorf("a redirected DELETE: rc=%d err=%q", rc, errs)
	}
	// and a 302 would turn the POST into a GET that then reports success
	rc, out, errs := obsapi("", "-X", "POST", "/source/home:u:Slowroll:1/found")
	if rc != exitFail || out != "" || !strings.Contains(errs, "302") {
		t.Errorf("a redirected POST: rc=%d out=%q err=%q", rc, out, errs)
	}
	for _, r := range f.seen {
		if r.Method != "GET" && !strings.HasPrefix(r.URL.Path, "/source/home:u:Slowroll:1/") {
			t.Errorf("%s %s reached the server", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/elsewhere" {
			t.Errorf("the POST was followed as a %s", r.Method)
		}
	}
}

func TestBatch(t *testing.T) {
	f := newFakeOBS(t)
	t.Setenv("sloguard", playground)
	dir := t.TempDir()
	in := strings.Join([]string{
		"# a comment, then a blank line",
		"",
		"/a?delay=60",
		"GET b?delay=30",
		"/c",
		"/saved " + dir + "/saved",
		"/missing " + dir + "/missing",
		"DELETE /source/openSUSE:Slowroll/pkg",
		"POST /source/home:u:Slowroll:1/pkg?cmd=rebuild",
		"/too many fields",
		"/d",
	}, "\n")
	rc, out, errs := obsapi(in, "batch", "-P", "3")

	// in input order although /a is the slowest; the POST echoes its path too
	if want := "</a>\n</b>\n</c>\n</source/home:u:Slowroll:1/pkg>\n</d>\n"; out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	if rc != exitGuard {
		t.Errorf("rc=%d, want the guard's %d to outrank the 404", rc, exitGuard)
	}
	for _, want := range []string{"GET /missing", "404", "GUARD: refusing", "/too many fields"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q: %q", want, errs)
		}
	}
	if b, _ := os.ReadFile(dir + "/saved"); string(b) != "</saved>\n" {
		t.Errorf("OUTFILE holds %q", b)
	}
	if left, _ := filepath.Glob(dir + "/*"); len(left) != 1 {
		t.Errorf("a failed request left something behind: %v", left)
	}
	for _, r := range f.seen {
		if r.Method == "DELETE" {
			t.Errorf("the refused DELETE reached the server")
		}
	}

	// one OUTFILE named twice: the two must not trip over each other
	same := dir + "/same"
	if rc, _, errs := obsapi("/x?delay=20 "+same+"\n/x?delay=20 "+same+"\n", "batch", "-P", "2"); rc != 0 {
		t.Errorf("the same OUTFILE twice: rc=%d err=%q", rc, errs)
	}
	if b, _ := os.ReadFile(same); string(b) != "</x>\n" {
		t.Errorf("the OUTFILE named twice holds %q", b)
	}
	if left, _ := filepath.Glob(dir + "/.*tmp*"); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	if rc, out, errs := obsapi("/a\n/b\n", "batch"); rc != 0 || out != "</a>\n</b>\n" || errs != "" {
		t.Errorf("clean batch: rc=%d out=%q err=%q", rc, out, errs)
	}
}
