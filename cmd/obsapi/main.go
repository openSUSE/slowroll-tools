// obsapi talks to the OBS REST API without the startup cost of python osc.
//
//	obsapi [-A apiurl] [-X method] [-d data | -T file] PATH
//	obsapi batch [-A apiurl] [-P n] < requests
//
// The first form takes the options of `osc api` that the tools use, with the
// same meaning; not a full URL, -a or -e. The second reads one request per
// line - "[METHOD] PATH [OUTFILE]" - and runs them over a pool of kept-alive
// connections, which is where the time goes when there are thousands of them.
//
// Credentials come from ~/.netrc, as for `curl -n` in tools/osc.sh. Mutating
// requests are subject to $sloguard as with osc_guard there, a little stricter.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	exitFail  = 1 // a request failed
	exitUsage = 2
	exitGuard = 9 // same as osc_guard in tools/osc.sh
)

const usage = `usage: obsapi [-A apiurl] [-X method] [-d data | -T file] PATH
       obsapi batch [-A apiurl] [-P n] < requests

batch reads one request per line: [METHOD] PATH [OUTFILE]
Without OUTFILE the response goes to stdout, in input order.
`

type cookie struct {
	value   string
	expires int64 // unix time; 0 for a session cookie
}

type client struct {
	base       *url.URL
	hc         *http.Client
	user, pass string
	guard      string // $sloguard; empty in production

	jarPath string
	mu      sync.Mutex
	cookies map[string]cookie
	dirty   bool
}

// guardError is a request that was refused locally and never sent.
type guardError string

func (e guardError) Error() string { return string(e) }

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("obsapi", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	apiurl := os.Getenv("apiurl")
	if apiurl == "" {
		apiurl = "https://api.opensuse.org"
	}
	fs.StringVar(&apiurl, "A", apiurl, "API `url`; default $apiurl")
	method := fs.String("X", "", "HTTP `method`; default GET, or PUT with -T")
	data := fs.String("d", "", "request body")
	file := fs.String("T", "", "read the request body from `file`")
	fs.StringVar(file, "f", "", "same as -T")
	parallel := fs.Int("P", 4, "batch: `n` requests in flight")

	// like osc api, take options before or after the path
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return exitUsage
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		rest = rest[1:]
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	hasBody := set["d"] || set["T"] || set["f"]

	batch := len(pos) > 0 && pos[0] == "batch"
	switch {
	case batch && (len(pos) != 1 || hasBody || set["X"] || *parallel < 1),
		!batch && (len(pos) != 1 || set["P"]),
		// osc api would send the data with a GET; make the caller say
		set["d"] && !set["X"],
		// -T "$unset" must not become a PUT of nothing over a real file
		(set["T"] || set["f"]) && *file == "",
		set["d"] && (set["T"] || set["f"]):
		fs.Usage()
		return exitUsage
	}

	c, err := newClient(apiurl, *parallel)
	if err != nil {
		fmt.Fprintf(stderr, "obsapi: %v\n", err)
		return exitUsage
	}
	defer c.saveCookies()

	if batch {
		return c.batch(stdin, stdout, stderr, *parallel)
	}

	var body []byte
	if *file != "" {
		if body, err = os.ReadFile(*file); err != nil {
			fmt.Fprintf(stderr, "obsapi: %v\n", err)
			return exitFail
		}
	} else if set["d"] {
		body = []byte(*data)
	}
	m := strings.ToUpper(*method)
	if m == "" {
		m = "GET"
		if hasBody {
			m = "PUT" // as osc api does for a file
		}
	}
	return report(stderr, m, pos[0], c.fetch(m, pos[0], body, stdout))
}

func newClient(apiurl string, conns int) (*client, error) {
	base, err := url.Parse(strings.TrimRight(apiurl, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, fmt.Errorf("bad apiurl %q", apiurl)
	}
	// With accelerate=1, tools/osc.sh rewrites $apiurl to http:// for the
	// local proxy it has curl connect to. We would connect to the real host
	// and send the password in the clear, so take such a URL for the https
	// one it stands for. Plain http is for this machine only.
	if ip := net.ParseIP(base.Hostname()); base.Scheme == "http" && base.Hostname() != "localhost" && !(ip != nil && ip.IsLoopback()) {
		if base.Port() != "" {
			return nil, fmt.Errorf("refusing to send a password over plain http to %s", base.Host)
		}
		base.Scheme = "https"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// the default of 2 would close and re-handshake the rest of the pool
	tr.MaxIdleConnsPerHost = conns
	tr.MaxConnsPerHost = conns
	hc := &http.Client{Transport: tr}
	// Only a read follows a redirect. Anything else would be sent on to a
	// place the guard has not seen, or quietly turned into a GET, so there
	// the redirect itself is the answer - and fetch treats it as a failure.
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if m := via[0].Method; m != "GET" && m != "HEAD" {
			return http.ErrUseLastResponse
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		// Go holds these back from another host name only, not from
		// another port or from plain http on the same one
		if req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
		}
		return nil
	}
	c := &client{
		base:    base,
		hc:      hc,
		guard:   os.Getenv("sloguard"),
		cookies: map[string]cookie{},
	}
	c.user, c.pass = netrcLookup(netrcPath(), base.Hostname())
	if dir := stateDir(); dir != "" {
		c.jarPath = filepath.Join(dir, "cookiejar-obsapi")
		c.loadCookies()
	}
	return c, nil
}

// httpError is a response the server marked as a failure.
type httpError struct {
	status string
	code   int
	body   []byte
}

func (e *httpError) Error() string { return e.status }

// Like osc, give a request three more tries when the connection fails or the
// server answers 500, 502 or 503, whatever the method. Without that a single
// hiccup turns into an empty answer, which the tools read as "no release
// counter".
const retries = 3

var retryWait = 2 * time.Second // doubles each time; the tests shorten it

func transient(method string, resp *http.Response, err error) bool {
	if err != nil {
		return true
	}
	switch resp.StatusCode {
	case 500, 502, 503:
		return true
	case 504: // only where asking again cannot repeat a change
		return method == "GET" || method == "HEAD"
	}
	return false
}

// fetch runs one request and streams a successful response body to out.
func (c *client) fetch(method, path string, body []byte, out io.Writer) error {
	u, err := url.Parse(c.base.String() + "/" + strings.TrimLeft(path, "/"))
	if err != nil {
		return err
	}
	if err := c.checkGuard(method, u); err != nil {
		return err
	}
	var resp *http.Response
	for try := 0; ; try++ {
		resp, err = c.send(method, u, body)
		if try == retries || !transient(method, resp, err) {
			break
		}
		if resp != nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // keep the connection
			resp.Body.Close()
		}
		time.Sleep(retryWait << try)
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	c.storeCookies(resp)
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &httpError{status: resp.Status, code: resp.StatusCode, body: b}
	}
	_, err = io.Copy(out, resp.Body)
	return err
}

// send makes one attempt at a request.
func (c *client) send(method string, u *url.URL, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	// the same headers osc sends; without Accept, Rails answers errors in HTML
	req.Header.Set("Accept", "application/xml")
	req.Header.Set("User-Agent", "obsapi (slowroll-tools)")
	if method == "PUT" || (method == "POST" && len(body) > 0) {
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	} else if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	// Always send the password too, as curl -n does: the session cookie only
	// saves the server from checking it, so a stale cookie costs nothing.
	if c.user != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	if h := c.cookieHeader(); h != "" {
		req.Header.Set("Cookie", h)
	}
	return c.hc.Do(req)
}

// report prints what went wrong with one request and returns its exit code.
func report(stderr io.Writer, method, path string, err error) int {
	if err == nil {
		return 0
	}
	var ge guardError
	if errors.As(err, &ge) {
		fmt.Fprintln(stderr, ge)
		return exitGuard
	}
	var he *httpError
	if errors.As(err, &he) {
		if b := bytes.TrimSpace(he.body); len(b) > 0 {
			fmt.Fprintf(stderr, "%s\n", b)
		}
		hint := ""
		if he.code == http.StatusUnauthorized {
			hint = " - check the ~/.netrc entry for the API host"
		}
		fmt.Fprintf(stderr, "obsapi: %s %s: %s%s\n", method, path, he.status, hint)
		return exitFail
	}
	fmt.Fprintf(stderr, "obsapi: %s %s: %v\n", method, path, err)
	return exitFail
}

// checkGuard is osc_guard from tools/osc.sh: with $sloguard set, refuse to
// modify anything outside that project prefix. It is deliberately stricter
// about odd input - it refuses what it cannot judge.
func (c *client) checkGuard(method string, u *url.URL) error {
	if c.guard == "" || method == "GET" || method == "HEAD" {
		return nil
	}
	refuse := func(what string) error {
		return guardError(fmt.Sprintf("GUARD: refusing %s (sloguard=%s): %s", what, c.guard, u.RequestURI()))
	}
	inside := func(prj string) bool {
		return prj == c.guard || strings.HasPrefix(prj, c.guard+":")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return refuse("a query it cannot parse")
	}
	segs := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	for i, s := range segs {
		segs[i], err = url.PathUnescape(s)
		if err != nil || segs[i] == "." || segs[i] == ".." || strings.Contains(segs[i], "/") {
			return refuse("an ambiguous path")
		}
	}
	for key := range q {
		// target_project[] and the like: the server may still see a target
		if key != "target_project" && strings.Contains(key, "target_project") {
			return refuse("an ambiguous target")
		}
	}
	// A target outside is refused whatever else the request says.
	targets := q["target_project"]
	for _, prj := range targets {
		if !inside(prj) {
			return refuse("to modify " + prj)
		}
	}
	// releasemulti posts to /source/openSUSE:Factory/PKG?cmd=release, so a
	// release is judged by where it lands alone. Only a release: for
	// anything else a target must not excuse what the path names.
	if method == "POST" && len(q["cmd"]) == 1 && q["cmd"][0] == "release" && len(targets) > 0 {
		return nil
	}
	// /source/PRJ/... or /build/PRJ/...
	if len(segs) < 2 {
		return refuse("a request that names no project")
	}
	if !inside(segs[1]) {
		return refuse("to modify " + segs[1])
	}
	return nil
}

type job struct {
	method, path, out string
	err               error
	body              bytes.Buffer
	done              chan struct{}
}

// batch runs the requests listed on stdin, at most parallel at a time, and
// writes the responses that name no OUTFILE to stdout in input order.
func (c *client) batch(stdin io.Reader, stdout, stderr io.Writer, parallel int) int {
	work := make(chan *job)
	// Completed responses wait here for their turn on stdout. The bound keeps
	// their number from growing with the input; each is held whole.
	ordered := make(chan *job, 4*parallel)

	var wg sync.WaitGroup
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				j.err = c.runJob(j)
				close(j.done)
			}
		}()
	}

	var scanErr error
	go func() {
		defer close(ordered)
		defer close(work)
		sc := bufio.NewScanner(stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			j := parseJob(line)
			ordered <- j
			if j.err != nil {
				close(j.done)
				continue
			}
			work <- j
		}
		scanErr = sc.Err()
	}()

	rc := 0
	for j := range ordered {
		<-j.done
		if j.err == nil {
			_, j.err = stdout.Write(j.body.Bytes())
		}
		// a guard refusal outranks an ordinary failure in the exit code
		if r := report(stderr, j.method, j.path, j.err); r == exitGuard || rc == 0 {
			rc = r
		}
	}
	wg.Wait()
	if scanErr != nil {
		fmt.Fprintf(stderr, "obsapi: reading requests: %v\n", scanErr)
		return exitFail
	}
	return rc
}

func parseJob(line string) *job {
	f := strings.Fields(line)
	j := &job{method: "GET", done: make(chan struct{})}
	// a method is all capitals, which no API path starts with
	if strings.Trim(f[0], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		j.method, f = f[0], f[1:]
	}
	switch len(f) {
	case 2:
		j.out = f[1]
		fallthrough
	case 1:
		j.path = f[0]
	default:
		j.path = line
		j.err = errors.New("want [METHOD] PATH [OUTFILE]")
	}
	return j
}

var tmpSeq atomic.Int64

func (c *client) runJob(j *job) error {
	if j.out == "" {
		return c.fetch(j.method, j.path, nil, &j.body)
	}
	// Never leave a partial OUTFILE behind: callers such as
	// collectbuildinfo take a non-empty file to mean the fetch succeeded.
	// The temporary name is hidden, because what a killed run leaves behind
	// must not show up in a `for f in dir/*` either - processbuildinfo would
	// take it for a package.
	name := fmt.Sprintf(".%s.tmp%d.%d", filepath.Base(j.out), os.Getpid(), tmpSeq.Add(1))
	tmp, err := os.OpenFile(filepath.Join(filepath.Dir(j.out), name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	err = c.fetch(j.method, j.path, nil, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), j.out)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// --- credentials -------------------------------------------------------------

func netrcPath() string {
	if p := os.Getenv("NETRC"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".netrc")
}

// netrcLookup returns the login for host, or for a "default" entry. Empty
// strings mean there is none, and requests then go out unauthenticated.
func netrcLookup(path, host string) (user, pass string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var defUser, defPass string
	var match, isDefault bool
	tok := netrcTokens(string(data))
	for i := 0; i < len(tok); i++ {
		switch tok[i] {
		case "machine", "default":
			if match && user != "" {
				return user, pass
			}
			user, pass = "", ""
			isDefault = tok[i] == "default"
			match = false
			if !isDefault && i+1 < len(tok) {
				i++
				match = tok[i] == host
			}
		case "login", "password":
			if i+1 >= len(tok) {
				break
			}
			i++
			switch {
			case tok[i-1] == "login" && match:
				user = tok[i]
			case tok[i-1] == "password" && match:
				pass = tok[i]
			case tok[i-1] == "login" && isDefault:
				defUser = tok[i]
			case tok[i-1] == "password" && isDefault:
				defPass = tok[i]
			}
		case "account":
			i++
		case "macdef":
			// macros run to a blank line, which the tokens have lost;
			// nothing we could use follows one in practice
			i = len(tok)
		}
	}
	if match && user != "" {
		return user, pass
	}
	return defUser, defPass
}

// netrcTokens splits a netrc as curl does: a line starting with # is a
// comment, and a quoted token may hold blanks and \-escapes.
func netrcTokens(data string) []string {
	var tok []string
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		for line != "" {
			end := strings.IndexAny(line, " \t")
			if end < 0 {
				end = len(line)
			}
			word := line[:end]
			if line[0] == '"' {
				var b strings.Builder
				for end = 1; end < len(line) && line[end] != '"'; end++ {
					ch := line[end]
					if ch == '\\' && end+1 < len(line) {
						end++
						switch ch = line[end]; ch {
						case 'n':
							ch = '\n'
						case 'r':
							ch = '\r'
						case 't':
							ch = '\t'
						}
					}
					b.WriteByte(ch)
				}
				word = b.String()
				end = min(end+1, len(line))
			}
			tok = append(tok, word)
			line = strings.TrimSpace(line[end:])
		}
	}
	return tok
}

// --- session cookie ----------------------------------------------------------
//
// OBS hands out a session cookie; presenting it saves the server the password
// check, some 20 ms per request. The jar holds only the cookies of one login
// at the API host: "host<TAB>login<TAB>name<TAB>value<TAB>expires". The login
// matters: a session is an identity, and with the one of another account we
// might act as that account whatever ~/.netrc says now.

func stateDir() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "osc") // next to the jars of osc and tools/osc.sh
}

func (c *client) loadCookies() {
	data, err := os.ReadFile(c.jarPath)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 || f[0] != c.base.Host || f[1] != c.user {
			continue
		}
		f = f[1:]
		exp, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || (exp != 0 && exp <= now) {
			continue
		}
		c.cookies[f[1]] = cookie{value: f[2], expires: exp}
	}
}

func (c *client) cookieHeader() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for name, ck := range c.cookies {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(name + "=" + ck.value)
	}
	return b.String()
}

func (c *client) storeCookies(resp *http.Response) {
	// after a redirect the response may be from a mirror: not its business
	if resp.Request.URL.Host != c.base.Host {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ck := range resp.Cookies() {
		var exp int64
		switch {
		case ck.MaxAge < 0:
			exp = -1
		case ck.MaxAge > 0:
			exp = time.Now().Unix() + int64(ck.MaxAge)
		case !ck.Expires.IsZero():
			exp = ck.Expires.Unix()
			if exp <= time.Now().Unix() {
				exp = -1
			}
		}
		old, had := c.cookies[ck.Name]
		if exp < 0 {
			delete(c.cookies, ck.Name)
			c.dirty = c.dirty || had
		} else if !had || old.value != ck.Value {
			c.cookies[ck.Name] = cookie{value: ck.Value, expires: exp}
			c.dirty = true
		}
	}
}

func (c *client) saveCookies() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty || c.jarPath == "" {
		return
	}
	var b strings.Builder
	for name, ck := range c.cookies {
		// a cookie value cannot contain a tab or newline, RFC 6265
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%d\n", c.base.Host, c.user, name, ck.value, ck.expires)
	}
	// best effort: without the jar we merely authenticate by password again
	if os.MkdirAll(filepath.Dir(c.jarPath), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.jarPath), "cookiejar-obsapi.tmp*") // mode 0600
	if err != nil {
		return
	}
	_, err = tmp.WriteString(b.String())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.jarPath)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}
