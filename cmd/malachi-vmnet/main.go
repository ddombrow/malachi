// Command malachi-vmnet runs inside a session's VM, which has no network,
// and is its one way out: it listens on the VM's loopback for HTTP proxy
// connections and carries each to malachi, on the host, over its standard
// input and output, one multiplexed stream per connection. malachi's proxy
// decides what each may reach (see package egress).
//
// It is built for Linux and shipped inside malachi (go tool task vmnet).
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"sync"

	"github.com/hashicorp/yamux"
)

// addr is where commands find the proxy (sandbox.VMProxy): HTTP_PROXY and
// HTTPS_PROXY in the VM name it.
const addr = "127.0.0.1:3128"

type stdio struct {
	io.Reader
	io.Writer
}

func (stdio) Close() error { return os.Stdin.Close() }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "malachi-vmnet:", err)
		os.Exit(1)
	}
}

func run() error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "ready") // malachi waits for this before commands run
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(stdio{os.Stdin, os.Stdout}, cfg)
	if err != nil {
		return err
	}
	go func() {
		<-sess.CloseChan() // malachi went away: so does the way out
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return nil
		}
		go relay(c, sess)
	}
}

func relay(c net.Conn, sess *yamux.Session) {
	defer c.Close()
	s, err := sess.Open()
	if err != nil {
		return
	}
	defer s.Close()
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(s, c)
		_ = s.Close()
	})
	_, _ = io.Copy(c, s)
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	wg.Wait()
}
