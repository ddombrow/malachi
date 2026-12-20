// Package egress is the way out of a VM whose own network is off: an HTTP
// proxy that malachi runs on the host. It lets a connection through only
// with the network on, to a port and host the user allowed, at a public
// address; it adds the user's credentials to requests for the hosts they
// name, within the methods and paths they allow, so the VM uses them
// without holding them; and it reports every connection.
//
// HTTPS goes through as an encrypted tunnel, but for hosts with
// credentials, whose requests the proxy reads to add them: for those it
// presents a certificate of its own authority (CACert), which the VM
// trusts.
//
// The package depends on nothing else in this module.
package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Rules are what the proxy lets through. The proxy asks for them on every
// connection and request, so a change takes effect at once.
type Rules struct {
	// Enabled is the network setting: off, nothing goes through.
	Enabled bool
	// Hosts allowed: names, "*.example.com" for subdomains, or presets
	// ("@go"). Empty allows every host at a public address.
	Hosts []string
	// Ports allowed; empty means 80 and 443.
	Ports       []int
	Credentials []Credential
}

// Credential is a header the proxy adds to HTTPS requests to Host (a name,
// or "*.example.com") whose method is in Methods (GET and HEAD when empty)
// and whose path starts with one of Paths (any when empty). Requests
// outside that go out without it.
type Credential struct {
	Host    string
	Header  string
	Value   string
	Methods []string
	Paths   []string
}

func (c Credential) applies(req *http.Request) bool {
	methods := c.Methods
	if len(methods) == 0 {
		methods = []string{http.MethodGet, http.MethodHead}
	}
	if req.Method == http.MethodTrace || !slices.ContainsFunc(methods, func(m string) bool { return strings.EqualFold(m, req.Method) }) {
		return false // TRACE would echo the credential back into the VM
	}
	// A method named in a header is one the server may take instead: any
	// of them, as servers differ in which of several they take.
	for _, h := range methodOverrides {
		for _, line := range req.Header.Values(h) {
			for v := range strings.SplitSeq(line, ",") {
				v = strings.TrimSpace(v)
				if v != "" && !slices.ContainsFunc(methods, func(m string) bool { return strings.EqualFold(m, v) }) {
					return false
				}
			}
		}
	}
	if len(c.Paths) == 0 {
		return true
	}
	// The path as sent, which the server reads: one that climbs out of a
	// prefix (/repos/you/../../user), or hides a climb or a slash in an
	// escape, gets nothing.
	p := req.URL.EscapedPath()
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") ||
		strings.Contains(p, "\\") || strings.Contains(p, "//") || path.Clean(p) != strings.TrimSuffix(p, "/") && path.Clean(p) != p {
		return false
	}
	return slices.ContainsFunc(c.Paths, func(prefix string) bool { return underPath(p, prefix) })
}

// underPath is whether p is prefix or below it. A prefix that does not end
// in a slash ends at a segment: /repos/you/app takes /repos/you/app and
// /repos/you/app/pulls, never /repos/you/app-secrets.
func underPath(p, prefix string) bool {
	if strings.HasSuffix(prefix, "/") || p == prefix {
		return strings.HasPrefix(p, prefix)
	}
	return strings.HasPrefix(p, prefix+"/")
}

// methodOverrides are the headers frameworks take a method from.
var methodOverrides = []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"}

// Event is one connection, or one request the proxy read.
type Event struct {
	Time time.Time `json:"time"`
	Host string    `json:"host"`
	Port int       `json:"port"`
	// Method and Path are set for requests the proxy read: plain HTTP, and
	// HTTPS to hosts with credentials. Status is the response's.
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	Status int    `json:"status,omitempty"`
	// Allowed is false for a refusal, which Reason explains.
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
	// Credential reports that a credential was added.
	Credential bool  `json:"credential,omitempty"`
	Sent       int64 `json:"sent,omitempty"`
	Received   int64 `json:"received,omitempty"`
}

// Proxy is the way out. Its zero value is not usable: see New.
type Proxy struct {
	rules func() Rules
	log   func(Event)
	ca    *ca
	// allowAddr decides the addresses dialed; PublicAddr, but in tests.
	allowAddr func(netip.Addr) bool
	transport *http.Transport

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	// ctx carries dials and requests under way, which CloseAll cancels.
	ctx    context.Context
	cancel context.CancelFunc
}

// context is what dials and requests started now run under.
func (p *Proxy) context() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctx
}

// New returns a proxy that asks rules what to let through and tells log of
// every connection and request (log may be nil).
func New(rules func() Rules, log func(Event)) (*Proxy, error) {
	authority, err := newCA()
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = func(Event) {}
	}
	p := &Proxy{rules: rules, log: log, ca: authority, allowAddr: PublicAddr, conns: map[net.Conn]struct{}{}}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dial,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		IdleConnTimeout:       time.Minute,
	}
	return p, nil
}

// CACert is the authority the VM must trust for requests to hosts with
// credentials, in PEM.
func (p *Proxy) CACert() []byte { return p.ca.pem }

// Serve handles connections from l until it fails.
func (p *Proxy) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go p.ServeConn(c)
	}
}

// CloseAll ends every connection under way, as turning the network off
// does.
func (p *Proxy) CloseAll() {
	p.mu.Lock()
	conns := slices.Collect(func(yield func(net.Conn) bool) {
		for c := range p.conns {
			if !yield(c) {
				return
			}
		}
	})
	// Dials and requests under way end too, and later ones start afresh.
	p.cancel()
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	p.transport.CloseIdleConnections()
}

// Close ends every connection and refuses new ones.
func (p *Proxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.CloseAll()
	p.transport.CloseIdleConnections()
}

func (p *Proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *Proxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

// ServeConn handles one client connection: HTTP proxy requests, plain
// ones until the client stops, or one CONNECT.
func (p *Proxy) ServeConn(c net.Conn) {
	defer c.Close()
	if !p.track(c) {
		return
	}
	defer p.untrack(c)
	br := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method == http.MethodConnect {
			p.connect(c, br, req)
			return
		}
		if !p.plain(c, req) {
			return
		}
	}
}

// refusal is why rules do not let host:port through, or "".
func refusal(r Rules, host string, port int) string {
	ports := r.Ports
	if len(ports) == 0 {
		ports = []int{80, 443}
	}
	switch {
	case !r.Enabled:
		return "the network is off"
	case !slices.Contains(ports, port):
		return fmt.Sprintf("port %d is not allowed", port)
	case !HostAllowed(r.Hosts, host):
		return "the host is not allowed"
	}
	return ""
}

func splitHostPort(hostport string, defaultPort int) (string, int, error) {
	host, ps, err := net.SplitHostPort(hostport)
	if err != nil {
		// Only a name or address without a port takes the default.
		if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
			hostport = hostport[1 : len(hostport)-1]
		}
		if _, perr := netip.ParseAddr(hostport); strings.Contains(hostport, ":") && perr != nil || hostport == "" || strings.ContainsAny(hostport, "[]/ ") {
			return "", 0, fmt.Errorf("bad host in %q", hostport)
		}
		return hostport, defaultPort, nil
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port <= 0 || port > 65535 {
		return "", 0, fmt.Errorf("bad port in %q", hostport)
	}
	return host, port, nil
}

func refuse(w io.Writer, status int, reason string) {
	body := "malachi's proxy refused this: " + reason + "\n"
	fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(body), body)
}

var errAddress = errors.New("the address is not on the internet (loopback, private, link-local or local)")

// dial connects to addr, but to no address that is not allowed: the
// check is on the address dialed, after DNS.
func (p *Proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: 15 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !p.allowAddr(ap.Addr()) {
				return errAddress
			}
			return nil
		},
	}
	return d.DialContext(ctx, network, addr)
}

func dialReason(err error) string {
	if errors.Is(err, errAddress) {
		return errAddress.Error()
	}
	return "cannot connect: " + err.Error()
}

// connect handles CONNECT: a tunnel, or, for a host with credentials, the
// requests inside it.
func (p *Proxy) connect(c net.Conn, br *bufio.Reader, req *http.Request) {
	ev := Event{Time: time.Now()}
	host, port, err := splitHostPort(req.Host, 443)
	ev.Host, ev.Port = host, port
	if err != nil {
		refuse(c, http.StatusBadRequest, err.Error())
		return
	}
	rules := p.rules()
	if reason := refusal(rules, host, port); reason != "" {
		ev.Reason = reason
		p.log(ev)
		refuse(c, http.StatusForbidden, reason)
		return
	}
	if creds := credentialsFor(rules, host); len(creds) > 0 {
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		p.intercept(&bufferedConn{Conn: c, r: br}, host, port)
		return
	}
	up, err := p.dial(p.context(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		ev.Reason = dialReason(err)
		p.log(ev)
		refuse(c, http.StatusBadGateway, ev.Reason)
		return
	}
	defer up.Close()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	ev.Allowed = true
	var once sync.Once
	stop := func() { once.Do(func() { _ = c.Close(); _ = up.Close() }) }
	var wg sync.WaitGroup
	wg.Go(func() {
		ev.Sent, _ = io.Copy(up, br)
		stop()
	})
	ev.Received, _ = io.Copy(c, up)
	stop()
	wg.Wait()
	p.log(ev)
}

func credentialsFor(r Rules, host string) []Credential {
	var out []Credential
	for _, c := range r.Credentials {
		// A preset names hosts anyone may serve from (a user's GitHub
		// Pages, raw content): never somewhere a credential goes.
		if !strings.HasPrefix(c.Host, "@") && HostAllowed([]string{c.Host}, host) {
			out = append(out, c)
		}
	}
	return out
}

// bufferedConn is a connection whose first bytes may already sit in a
// reader.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// intercept reads the requests a client sends to host through a tunnel,
// adds credentials that apply, and sends them on.
func (p *Proxy) intercept(c net.Conn, host string, port int) {
	tc := tls.Server(c, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.ca.leaf(host) },
		NextProtos:     []string{"http/1.1"},
		MinVersion:     tls.VersionTLS12,
	})
	defer tc.Close()
	if err := tc.Handshake(); err != nil {
		p.log(Event{Time: time.Now(), Host: host, Port: port, Reason: "the client did not accept malachi's certificate: " + err.Error()})
		return
	}
	br := bufio.NewReader(tc)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if !p.forward(tc, req, "https", host, port) {
			return
		}
	}
}

// plain forwards a plain HTTP proxy request, and reports whether the
// connection may carry another.
func (p *Proxy) plain(c net.Conn, req *http.Request) bool {
	if req.URL.Scheme != "http" || req.URL.Host == "" {
		refuse(c, http.StatusBadRequest, "only http:// requests and CONNECT are proxied")
		return false
	}
	host, port, err := splitHostPort(req.URL.Host, 80)
	if err != nil {
		refuse(c, http.StatusBadRequest, err.Error())
		return false
	}
	return p.forward(c, req, "http", host, port)
}

// forward sends one request on and writes its response back, and reports
// whether the connection may carry another.
func (p *Proxy) forward(w io.Writer, req *http.Request, scheme, host string, port int) bool {
	ev := Event{Time: time.Now(), Host: host, Port: port, Method: req.Method, Path: req.URL.Path}
	rules := p.rules()
	if reason := refusal(rules, host, port); reason != "" {
		ev.Reason = reason
		p.log(ev)
		refuse(w, http.StatusForbidden, reason)
		return false
	}
	req.RequestURI = ""
	// The request goes to the host checked, under its name: a Host header
	// of the client's own could route it, credential and all, to another
	// site behind the same front (a CDN).
	req.Host = ""
	req.URL.Scheme, req.URL.Host = scheme, host
	if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
		req.URL.Host = net.JoinHostPort(host, strconv.Itoa(port))
	}
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")
	if scheme == "https" {
		set := map[string]bool{}
		for _, cr := range credentialsFor(rules, host) {
			if h := http.CanonicalHeaderKey(cr.Header); !set[h] && cr.applies(req) {
				req.Header.Set(h, cr.Value)
				set[h], ev.Credential = true, true
			}
		}
	}
	resp, err := p.transport.RoundTrip(req.WithContext(p.context()))
	if err != nil {
		ev.Reason = dialReason(err)
		p.log(ev)
		refuse(w, http.StatusBadGateway, ev.Reason)
		return false
	}
	defer resp.Body.Close()
	ev.Allowed, ev.Status = true, resp.StatusCode
	cw := &countingWriter{w: w}
	err = resp.Write(cw)
	ev.Received = cw.n
	if req.ContentLength > 0 {
		ev.Sent = req.ContentLength
	}
	p.log(ev)
	return err == nil && !req.Close && !resp.Close
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}
