package coding

import (
	"encoding/base64"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/ddombrow/malachi/egress"
	"github.com/ddombrow/malachi/sandbox"
)

// In VM mode the VM has no network: its way out is a proxy in malachi
// (package egress), which follows the session's network setting as it
// changes, reaches only the hosts the user allowed (sandbox.fetchHosts)
// at public addresses, adds the credentials the user configured
// (sandbox.credentials) so the VM uses them without holding them, and
// reports every connection (NetworkEvent).

// NetworkEvent reports a connection from the VM, or a request the proxy
// read. It is a malachi addition.
type NetworkEvent struct {
	egress.Event
}

// Notice is the event as a line for the user.
func (e NetworkEvent) Notice() string {
	target := e.Host
	if e.Port != 80 && e.Port != 443 {
		target = fmt.Sprintf("%s:%d", e.Host, e.Port)
	}
	if e.Method != "" {
		target = e.Method + " " + target + e.Path
	}
	switch {
	case !e.Allowed:
		return "network: refused " + target + ": " + e.Reason
	case e.Credential:
		return fmt.Sprintf("network: %s (%d) with your credential", target, e.Status)
	case e.Status != 0:
		return fmt.Sprintf("network: %s (%d)", target, e.Status)
	}
	return "network: " + target
}

// CredentialSetting is a credential the VM's proxy adds for you: Header
// set to Value (with $NAME or ${NAME} taken from malachi's environment,
// such as its .env) on HTTPS requests to Host whose method is in Methods
// (GET and HEAD unless listed) and path starts with one of Paths (any
// unless listed).
type CredentialSetting struct {
	Host    string   `json:"host"`
	Header  string   `json:"header"`
	Value   string   `json:"value"`
	Methods []string `json:"methods,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	// Basic, a user name, makes the header HTTP Basic authentication of
	// that user with Value as the password, as git over HTTPS sends it;
	// Header is Authorization unless named.
	Basic string `json:"basic,omitempty"`
	// Env names a variable every command in the VM gets, set to a
	// stand-in (CredentialStandIn): a tool that will not start without a
	// token in its environment (gh with GH_TOKEN, an SDK) then sends the
	// stand-in, and the proxy puts the real one in its place. The VM
	// never holds the credential either way.
	Env string `json:"env,omitempty"`
}

// CredentialStandIn is what a credential's Env variable holds in the VM.
// It is worth nothing anywhere: the proxy sets the header the
// credential names, whatever the request held.
const CredentialStandIn = "malachi-proxy-adds-the-credential"

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// credentials are the settings' credentials as the proxy takes them, or
// what is wrong with one: no host or header, or a value that comes out
// empty (its variable is not set), which would only fail later as a
// refusal from the host.
//
// env are the stand-ins commands in the VM get, NAME=value
// (sandbox.Policy.VMEnv).
func (s *Settings) credentials() (creds []egress.Credential, env []string, err error) {
	for i, c := range s.Sandbox.Credentials {
		v := os.ExpandEnv(c.Value)
		header := c.Header
		if header == "" && c.Basic != "" {
			header = "Authorization"
		}
		switch {
		case c.Host == "" || header == "":
			return nil, nil, fmt.Errorf("sandbox.credentials[%d] needs a host and a header", i)
		case strings.HasPrefix(c.Host, "@"):
			return nil, nil, fmt.Errorf("sandbox.credentials[%d]: %s is a preset of many hosts, some anyone can serve from; name the host the credential is for", i, c.Host)
		case strings.TrimSpace(v) == "":
			return nil, nil, fmt.Errorf("sandbox.credentials[%d] (%s): the value %q is empty; set the variables it names (in malachi's .env, say)", i, c.Host, c.Value)
		case strings.Contains(c.Basic, ":"):
			return nil, nil, fmt.Errorf("sandbox.credentials[%d] (%s): the basic user %q holds a colon, which ends a user name there", i, c.Host, c.Basic)
		case c.Env != "" && !envNamePattern.MatchString(c.Env):
			return nil, nil, fmt.Errorf("sandbox.credentials[%d] (%s): env %q is not a variable name", i, c.Host, c.Env)
		case c.Env != "" && sandbox.VMSetsEnv(c.Env):
			return nil, nil, fmt.Errorf("sandbox.credentials[%d] (%s): env %s is a variable the VM sets itself", i, c.Host, c.Env)
		}
		if c.Basic != "" {
			v = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Basic+":"+v))
		}
		creds = append(creds, egress.Credential{Host: c.Host, Header: header, Value: v, Methods: c.Methods, Paths: c.Paths})
		if c.Env != "" && !slices.Contains(env, c.Env+"="+CredentialStandIn) {
			env = append(env, c.Env+"="+CredentialStandIn)
		}
	}
	return creds, env, nil
}

// netOut is the way out of a jobManager's VMs. Its proxy lasts as long
// as the manager, so a reopened session keeps it, and its authority.
type netOut struct {
	mu     sync.Mutex
	proxy  *egress.Proxy
	rules  func() egress.Rules
	log    func(egress.Event)
	notice func(string)
}

// bindVM sets what the proxy lets through, who hears of it, and who hears
// of the VM's notices (VMNoticeEvent). Until a session binds them, nothing
// goes through.
func (m *jobManager) bindVM(rules func() egress.Rules, log func(egress.Event), notice func(string)) {
	m.net.mu.Lock()
	m.net.rules, m.net.log, m.net.notice = rules, log, notice
	m.net.mu.Unlock()
}

// vmNotice passes a notice from starting a VM to the bound session.
func (m *jobManager) vmNotice(text string) {
	m.net.mu.Lock()
	notice := m.net.notice
	m.net.mu.Unlock()
	if notice != nil {
		notice(text)
	}
}

// VMNoticeEvent tells of something about the session's VM that takes a
// while (making its image) or goes otherwise than set up (its volumes in
// use elsewhere). It is a malachi addition.
type VMNoticeEvent struct {
	Text string `json:"text"`
}

// vmEgress is the way out for a new VM, starting the proxy the first time.
func (m *jobManager) vmEgress() (*sandbox.VMEgress, error) {
	n := &m.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.proxy == nil {
		p, err := egress.New(func() egress.Rules {
			n.mu.Lock()
			rules := n.rules
			n.mu.Unlock()
			if rules == nil {
				return egress.Rules{}
			}
			return rules()
		}, func(e egress.Event) {
			n.mu.Lock()
			log := n.log
			n.mu.Unlock()
			if log != nil {
				log(e)
			}
		})
		if err != nil {
			return nil, err
		}
		n.proxy = p
	}
	return &sandbox.VMEgress{Serve: n.proxy.ServeConn, CACert: n.proxy.CACert()}, nil
}

// cutNet ends the connections under way, for the network turned off.
func (m *jobManager) cutNet() {
	m.net.mu.Lock()
	p := m.net.proxy
	m.net.mu.Unlock()
	if p != nil {
		p.CloseAll()
	}
}

func (m *jobManager) closeNet() {
	m.net.mu.Lock()
	p := m.net.proxy
	m.net.proxy = nil
	m.net.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// egressRules is what the VM's proxy lets through now.
func (s *Session) egressRules() egress.Rules {
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	return egress.Rules{Enabled: s.sandbox.Network, Hosts: s.netHosts, Credentials: s.credentials}
}

func (s *Session) netEvent(e egress.Event) { s.emit(NetworkEvent{e}) }

func (s *Session) vmNoticeEvent(text string) { s.emit(VMNoticeEvent{Text: text}) }
