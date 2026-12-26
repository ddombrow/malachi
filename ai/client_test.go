package ai

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// serve starts a server on HTTP/1 and HTTP/2 in turn, and gives f a client
// for each with the stall timeout.
func serve(t *testing.T, stall time.Duration, h http.HandlerFunc, f func(t *testing.T, c *http.Client, url string)) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[h2], func(t *testing.T) {
			srv := httptest.NewUnstartedServer(h)
			srv.EnableHTTP2 = h2
			if h2 {
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()
			f(t, &http.Client{Transport: &stallTransport{base: srv.Client().Transport, after: stall}}, srv.URL)
		})
	}
}

func isStall(err error) bool {
	var se *StalledError
	return errors.As(err, &se)
}

func TestSilenceIsAStall(t *testing.T) {
	const stall = 150 * time.Millisecond
	serve(t, stall, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/partway" {
			_, _ = io.WriteString(w, "some")
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}, func(t *testing.T, c *http.Client, url string) {
		if _, err := c.Get(url + "/unanswered"); !isStall(err) || NetworkErrorName(err) != agent.DiagnosticNameStalled {
			t.Errorf("no response: %v", err)
		}
		resp, err := c.Get(url + "/partway")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if got, err := io.ReadAll(resp.Body); string(got) != "some" || !isStall(err) {
			t.Errorf("partway: %q, %v", got, err)
		}
		// The caller giving up is not a stall.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"/unanswered", nil)
		if _, err := c.Do(req); !errors.Is(err, context.DeadlineExceeded) || isStall(err) {
			t.Errorf("caller's deadline: %v", err)
		}
	})
}

func TestSlowIsNotAStall(t *testing.T) {
	// The reply takes longer than the limit in all, as does the reader once.
	const stall = 400 * time.Millisecond
	serve(t, stall, func(w http.ResponseWriter, r *http.Request) {
		for range 6 {
			_, _ = io.WriteString(w, ": keep-alive\n")
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}, func(t *testing.T, c *http.Client, url string) {
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadFull(resp.Body, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(stall + 100*time.Millisecond)
		if rest, err := io.ReadAll(resp.Body); err != nil || len(rest) != 6*13-4 {
			t.Errorf("%d bytes, %v", len(rest), err)
		}
	})
}

func TestStallIsNotRetriedInPlace(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()
	err := JSONClient{BaseURL: srv.URL, HTTPClient: NewHTTPClient(100 * time.Millisecond)}.Post(context.Background(), "/", 1, nil)
	if !isStall(err) || calls.Load() != 1 {
		t.Errorf("%v after %d calls", err, calls.Load())
	}
}

func TestWrongSetupIsNotRetried(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	tlsServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	defer tlsServer.Close()
	plainServer := httptest.NewServer(http.NotFoundHandler())
	defer plainServer.Close()
	// Something that speaks neither HTTP nor TLS.
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "220 mail.example.com ready\r\n")
			c.Close()
		}
	}()
	for name, base := range map[string]string{
		"https to an http server": strings.Replace(plainServer.URL, "http:", "https:", 1),
		"https to something else": "https://" + other.Addr().String(),
		"no such port":            "http://127.0.0.1:99999/v1", "a port and no host": "https://:443/v1",
		"no address": "", "no host": "https://", "no scheme": "api.example.com/v1", "untrusted certificate": tlsServer.URL,
	} {
		start := time.Now()
		err := JSONClient{BaseURL: base}.Post(context.Background(), "/", 1, nil)
		if err == nil || NetworkErrorName(err) != agent.DiagnosticNameUnusable || time.Since(start) > 900*time.Millisecond {
			t.Errorf("%s: %v after %s", name, err, time.Since(start))
		}
	}
	// Nobody listening may be a server starting up.
	closed := httptest.NewServer(nil)
	closed.Close()
	err = JSONClient{BaseURL: closed.URL, MaxRetries: -1}.Post(context.Background(), "/", 1, nil)
	if err == nil || !RetryInPlace(err) || NetworkErrorName(err) != "NetworkError" {
		t.Errorf("refused connection: %v", err)
	}
}

// An error status whose body never comes ends at the first stall: as one if
// the server is broken, and as the refusal if it said no.
func TestErrorBodyThatStalls(t *testing.T) {
	for status, wantStall := range map[int]bool{502: true, 401: false, 429: false} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			w.WriteHeader(status)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		err := JSONClient{BaseURL: srv.URL, HTTPClient: NewHTTPClient(100 * time.Millisecond)}.Post(context.Background(), "/", 1, nil)
		var he *HTTPError
		if isStall(err) != wantStall || !wantStall && (!errors.As(err, &he) || he.Status != status) || calls.Load() != 1 {
			t.Errorf("%d: %v after %d calls", status, err, calls.Load())
		}
		srv.Close()
	}
}

func TestClientPingsIdleConnections(t *testing.T) {
	tr := transport().(*http.Transport)
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != pingAfter || tr.HTTP2.PingTimeout != pingTimeout || !tr.ForceAttemptHTTP2 || tr.Proxy == nil {
		t.Errorf("transport: %+v", tr)
	}
}

// A connection that stops carrying data without closing, as when the
// computer has slept, fails long before the stall timeout, and the next
// request does not use it.
func TestDeadConnectionIsNoticed(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "some")
		w.(http.Flusher).Flush()
		if r.URL.Path == "/hang" {
			<-r.Context().Done()
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	base := newTransport(50*time.Millisecond, 50*time.Millisecond).(*http.Transport)
	base.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	var dead atomic.Pointer[deafConn]
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		d := &deafConn{Conn: c}
		dead.Store(d)
		return d, nil
	}
	c := &http.Client{Transport: &stallTransport{base: base, after: 5 * time.Second}}
	resp, err := c.Get(srv.URL + "/hang")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("spoke %s", resp.Proto)
	}
	dead.Load().deaf.Store(true)
	if got, err := io.ReadAll(resp.Body); err == nil || isStall(err) {
		t.Errorf("read %q, %v", got, err)
	}
	next, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	next.Body.Close()
}

// deafConn, once deaf, drops what it is sent and what arrives.
type deafConn struct {
	net.Conn
	deaf atomic.Bool
}

func (c *deafConn) Write(p []byte) (int, error) {
	if c.deaf.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *deafConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || !c.deaf.Load() {
			return n, err
		}
	}
}
