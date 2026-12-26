package ai

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// DefaultStallTimeout is how long a provider may send nothing before it is
// taken to have hung. It is long because silence is often a model thinking,
// which some providers send no sign of, and because the request sent again
// is paid for again.
const DefaultStallTimeout = 15 * time.Minute

// An HTTP/2 connection that has been silent for pingAfter is pinged, and is
// dead if the answer takes longer than pingTimeout: the computer slept, or
// changed networks. That says nothing of a provider that is up but stuck.
const (
	pingAfter   = 30 * time.Second
	pingTimeout = 15 * time.Second
)

// StalledError is a provider that sent nothing for After.
type StalledError struct{ After time.Duration }

func (e *StalledError) Error() string {
	return fmt.Sprintf("the provider sent nothing for %s", e.After)
}

// Timeout makes it a net.Error timeout.
func (e *StalledError) Timeout() bool   { return true }
func (e *StalledError) Temporary() bool { return true }

func stalled(err error) bool {
	var se *StalledError
	return errors.As(err, &se)
}

// unusable reports that err comes of the provider's address or certificate.
// A name that does not resolve is not among them: that is also how being
// offline looks.
func unusable(err error) bool {
	var (
		cert   *tls.CertificateVerificationError
		notTLS tls.RecordHeaderError
		addr   *net.AddrError // a port that does not exist, say
	)
	if errors.As(err, &cert) || errors.As(err, &notTLS) || errors.As(err, &addr) || errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		return false
	}
	u, perr := url.Parse(ue.URL)
	return perr != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https"
}

// RetryInPlace reports whether a request that failed in transport is worth
// a provider's own quick retries. A stall is not: it has waited long enough,
// and may be billed for each time, so whether to go on is for the caller.
func RetryInPlace(err error) bool { return !stalled(err) && !unusable(err) }

// ReadErrorBody reads and closes the body of an error reply, for its
// message. stall is set when the provider went silent before the end of it,
// which makes the request not worth retrying in place: report the stall for
// a server error, and any other status as usual, since it says more.
func ReadErrorBody(resp *http.Response) (body string, stall error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if stalled(err) {
		stall = err
	}
	return string(raw), stall
}

// NetworkErrorName is the diagnostic name of a transport failure: it tells
// timeouts, stalls and a wrong setup from a dropped connection.
func NetworkErrorName(err error) string {
	var ne net.Error
	switch {
	case stalled(err):
		return agent.DiagnosticNameStalled
	case unusable(err):
		return agent.DiagnosticNameUnusable
	case errors.As(err, &ne) && ne.Timeout():
		return agent.DiagnosticNameTimeout
	}
	return "NetworkError"
}

// NewHTTPClient returns a client for providers. A request fails with a
// *StalledError once the provider has sent nothing for stall, be it before
// the response or partway through its body; any byte counts, keep-alives
// too. Zero is DefaultStallTimeout and negative is no limit. There is no
// limit on how long a response takes in all.
func NewHTTPClient(stall time.Duration) *http.Client {
	if stall == 0 {
		stall = DefaultStallTimeout
	}
	if stall < 0 {
		return &http.Client{Transport: transport()}
	}
	return &http.Client{Transport: &stallTransport{base: transport(), after: stall}}
}

// StallTimeout is the limit a client from NewHTTPClient has; 0 is none.
func StallTimeout(c *http.Client) time.Duration {
	if t, ok := c.Transport.(*stallTransport); ok {
		return t.after
	}
	return 0
}

// transport is http.DefaultTransport, with pings, shared by every client so
// that they share connections.
var transport = sync.OnceValue(func() http.RoundTripper { return newTransport(pingAfter, pingTimeout) })

func newTransport(pingAfter, pingTimeout time.Duration) http.RoundTripper {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	t = t.Clone()
	if t.HTTP2 == nil {
		t.HTTP2 = &http.HTTP2Config{}
	}
	t.HTTP2.SendPingTimeout, t.HTTP2.PingTimeout = pingAfter, pingTimeout
	return t
}

type stallTransport struct {
	base  http.RoundTripper
	after time.Duration
}

func (t *stallTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	b := &stallBody{ctx: ctx, cancel: cancel, after: t.after}
	b.timer = time.AfterFunc(t.after, func() { cancel(&StalledError{After: t.after}) })
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	b.timer.Stop()
	if err != nil {
		err = b.explain(err)
		cancel(nil)
		return nil, err
	}
	b.body, resp.Body = resp.Body, b
	return resp, nil
}

// stallBody is a response body whose reads fail when one waits too long. The
// clock runs only during a read, so a slow consumer is not a stall.
type stallBody struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	after  time.Duration
}

func (b *stallBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.after)
	n, err := b.body.Read(p)
	b.timer.Stop()
	if err != nil && err != io.EOF {
		err = b.explain(err)
	}
	return n, err
}

// explain is the stall that cancelled the request, if one did, else err.
func (b *stallBody) explain(err error) error {
	if cause := context.Cause(b.ctx); stalled(cause) {
		return cause
	}
	return err
}

func (b *stallBody) Close() error {
	b.timer.Stop()
	defer b.cancel(nil)
	return b.body.Close()
}
