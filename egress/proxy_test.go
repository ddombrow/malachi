package egress

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testProxy serves a proxy on loopback, which it may reach (tests have no
// other servers), and collects its events.
type testProxy struct {
	*Proxy
	url    *url.URL
	mu     sync.Mutex
	rules  Rules
	events []Event
}

func newTestProxy(t *testing.T, rules Rules) *testProxy {
	t.Helper()
	tp := &testProxy{rules: rules}
	p, err := New(func() Rules {
		tp.mu.Lock()
		defer tp.mu.Unlock()
		return tp.rules
	}, func(e Event) {
		tp.mu.Lock()
		tp.events = append(tp.events, e)
		tp.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	p.allowAddr = func(netip.Addr) bool { return true }
	tp.Proxy = p
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); p.Close() })
	go p.Serve(ln)
	tp.url, _ = url.Parse("http://" + ln.Addr().String())
	return tp
}

func (tp *testProxy) setRules(r Rules) {
	tp.mu.Lock()
	tp.rules = r
	tp.mu.Unlock()
}

func (tp *testProxy) lastEvent(t *testing.T) Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		tp.mu.Lock()
		n := len(tp.events)
		var e Event
		if n > 0 {
			e = tp.events[n-1]
		}
		tp.mu.Unlock()
		if n > 0 {
			return e
		}
		if time.Now().After(deadline) {
			t.Fatal("no event")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (tp *testProxy) client(roots *x509.CertPool) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyURL(tp.url),
		TLSClientConfig:   &tls.Config{RootCAs: roots},
		DisableKeepAlives: true,
	}}
}

func port(t *testing.T, srv *httptest.Server) int {
	u, _ := url.Parse(srv.URL)
	p, _ := strconv.Atoi(u.Port())
	return p
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPlainHTTPFollowsTheRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") }))
	defer srv.Close()
	tp := newTestProxy(t, Rules{Enabled: true, Ports: []int{port(t, srv)}})
	c := tp.client(nil)
	if code, body := get(t, c, srv.URL+"/x"); code != 200 || body != "hello" {
		t.Fatalf("allowed: %d %q", code, body)
	}
	if e := tp.lastEvent(t); !e.Allowed || e.Method != "GET" || e.Path != "/x" || e.Status != 200 {
		t.Fatalf("event %+v", e)
	}
	for _, c2 := range []struct {
		rules Rules
		want  string
	}{
		{Rules{Enabled: false, Ports: []int{port(t, srv)}}, "the network is off"},
		{Rules{Enabled: true}, "port"},
		{Rules{Enabled: true, Ports: []int{port(t, srv)}, Hosts: []string{"example.com"}}, "not allowed"},
	} {
		tp.setRules(c2.rules)
		if code, body := get(t, c, srv.URL); code != http.StatusForbidden || !strings.Contains(body, c2.want) {
			t.Errorf("rules %+v: %d %q, want a refusal saying %q", c2.rules, code, body, c2.want)
		}
		if e := tp.lastEvent(t); e.Allowed || !strings.Contains(e.Reason, c2.want) {
			t.Errorf("event %+v", e)
		}
	}
}

func TestLocalAddressesAreRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	tp := newTestProxy(t, Rules{Enabled: true, Ports: []int{port(t, srv)}})
	tp.allowAddr = PublicAddr
	if code, body := get(t, tp.client(nil), srv.URL); code != http.StatusBadGateway || !strings.Contains(body, "not on the internet") {
		t.Fatalf("%d %q", code, body)
	}
}

func TestHTTPSTunnelsWithoutCredentials(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "secret page") }))
	defer srv.Close()
	tp := newTestProxy(t, Rules{Enabled: true, Ports: []int{port(t, srv)}})
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	if code, body := get(t, tp.client(roots), srv.URL); code != 200 || body != "secret page" {
		t.Fatalf("%d %q", code, body)
	}
	if e := tp.lastEvent(t); !e.Allowed || e.Method != "" || e.Received == 0 {
		t.Fatalf("a tunnel's event %+v: the proxy does not read it", e)
	}
}

func TestCredentialsAreAddedWithinTheirScope(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Host, "127.0.0.1") {
			io.WriteString(w, "reached as "+r.Host+" ")
		}
		io.WriteString(w, r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	tp := newTestProxy(t, Rules{Enabled: true, Ports: []int{port(t, srv)}, Credentials: []Credential{
		{Host: "127.0.0.1", Header: "Authorization", Value: "Bearer s3cret", Paths: []string{"/repos/me/"}},
	}})
	upstream := x509.NewCertPool()
	upstream.AddCert(srv.Certificate())
	tp.transport.TLSClientConfig = &tls.Config{RootCAs: upstream}
	vmRoots := x509.NewCertPool() // the VM trusts malachi's authority
	if !vmRoots.AppendCertsFromPEM(tp.CACert()) {
		t.Fatal("bad CA PEM")
	}
	c := tp.client(vmRoots)

	if _, body := get(t, c, srv.URL+"/repos/me/x"); body != "GET /repos/me/x auth=Bearer s3cret" {
		t.Fatalf("in scope: %q", body)
	}
	if e := tp.lastEvent(t); !e.Credential || e.Path != "/repos/me/x" {
		t.Fatalf("event %+v", e)
	}
	if _, body := get(t, c, srv.URL+"/repos/other/x"); body != "GET /repos/other/x auth=" {
		t.Fatalf("out of the paths: %q", body)
	}
	resp, err := c.Post(srv.URL+"/repos/me/x", "text/plain", strings.NewReader("data"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "POST /repos/me/x auth=" {
		t.Fatalf("POST, outside the default methods: %q", b)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/repos/me/x", nil)
	req.Host = "evil.example"
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "evil") {
		t.Fatalf("the client's Host header reached the host with the credential: %q", b)
	}
	if (Credential{Methods: []string{"TRACE", "GET"}}).applies(httptest.NewRequest("TRACE", "https://h/", nil)) {
		t.Fatal("a credential applies to TRACE, which echoes it back")
	}
}

func TestCredentialPathsCannotBeClimbedOutOf(t *testing.T) {
	c := Credential{Paths: []string{"/repos/me/"}}
	for target, want := range map[string]bool{
		"/repos/me/x":                  true,
		"/repos/me/x/":                 true,
		"/repos/me/../../user/emails":  false,
		"/repos/me/%2e%2e/%2E%2E/user": false,
		"/repos/me/x%2f..%2f..%2fuser": false,
		"/repos/me/./x":                false,
		"/repos/me//x":                 false,
		"/repos/me\\..\\..\\user":      false,
		"/repos/other/x":               false,
	} {
		req := httptest.NewRequest("GET", "https://api.example"+target, nil)
		if got := c.applies(req); got != want {
			t.Errorf("%s: applies = %v, want %v", target, got, want)
		}
	}
	// A prefix without a slash at its end ends at a segment.
	app := Credential{Paths: []string{"/repos/me/app"}}
	for target, want := range map[string]bool{
		"/repos/me/app":         true,
		"/repos/me/app/":        true,
		"/repos/me/app/pulls":   true,
		"/repos/me/app-secrets": false,
		"/repos/me/apps":        false,
	} {
		req := httptest.NewRequest("GET", "https://api.example"+target, nil)
		if got := app.applies(req); got != want {
			t.Errorf("%s under /repos/me/app: applies = %v, want %v", target, got, want)
		}
	}
	req := httptest.NewRequest("GET", "https://api.example/repos/me/x", nil)
	req.Header.Set("X-HTTP-Method-Override", "DELETE")
	if c.applies(req) {
		t.Error("a GET that asks to be a DELETE got the credential")
	}
	for _, values := range [][]string{{"GET", "DELETE"}, {"GET, DELETE"}} {
		req = httptest.NewRequest("GET", "https://api.example/repos/me/x", nil)
		req.Header["X-Http-Method-Override"] = values
		if c.applies(req) {
			t.Errorf("a GET with method overrides %q got the credential", values)
		}
	}
}

func TestCredentialsNeverGoToPresets(t *testing.T) {
	r := Rules{Credentials: []Credential{{Host: "@github", Header: "Authorization", Value: "x"}}}
	if got := credentialsFor(r, "evil.github.io"); len(got) != 0 {
		t.Fatalf("a credential for a preset went to %v", got)
	}
}

func TestCloseAllEndsTunnels(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			io.Copy(io.Discard, c)
		}
	}()
	p, _ := strconv.Atoi(strings.Split(ln.Addr().String(), ":")[1])
	tp := newTestProxy(t, Rules{Enabled: true, Ports: []int{p}})
	c, err := net.Dial("tcp", tp.url.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "CONNECT "+ln.Addr().String()+" HTTP/1.1\r\nHost: x\r\n\r\n")
	buf := make([]byte, 64)
	if n, _ := c.Read(buf); !strings.Contains(string(buf[:n]), "200") {
		t.Fatalf("CONNECT: %q", buf[:n])
	}
	tp.CloseAll()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(buf); err == nil {
		t.Fatal("the tunnel is still open after CloseAll")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the tunnel is still open after CloseAll")
	}
}

func TestHostsAndPresets(t *testing.T) {
	for host, want := range map[string]bool{"proxy.golang.org": true, "api.github.com": true, "github.com": true, "evil.com": false} {
		if got := HostAllowed([]string{"@go", "@github"}, host); got != want {
			t.Errorf("%s: %v", host, got)
		}
	}
	if HostAllowed([]string{"@nonsense"}, "evil.com") {
		t.Error("an unknown preset allowed a host")
	}
	if !HostAllowed(nil, "anything.example") {
		t.Error("an empty list allows every host")
	}
}
