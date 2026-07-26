package main

import (
	"net"
	"net/http"
	"sync"

	"curtisanalytical.com/noplin/internal/config"
)

// newHTTPServer builds an http.Server with the configured listener hardening
// applied. ReadHeaderTimeout alone (the previous setting) bounds only the
// header phase: with ReadTimeout unset, Go derives IdleTimeout from it and
// leaves both at zero, so a peer that completes its headers can hold a
// connection — and its goroutine and buffers — indefinitely, either by
// drip-feeding a request body or by simply going idle on a keep-alive.
func newHTTPServer(cfg config.Config, addr string, h http.Handler) (*http.Server, config.ListenerTimeouts, error) {
	t, err := cfg.ListenerTimeouts()
	if err != nil {
		return nil, t, err
	}
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: t.ReadHeader,
		ReadTimeout:       t.Read,
		WriteTimeout:      t.Write,
		IdleTimeout:       t.Idle,
		MaxHeaderBytes:    t.MaxHeaderBytes,
	}, t, nil
}

// listen opens the listener for srv, wrapping it in a connection cap when one
// is configured. Callers use srv.Serve(l) rather than srv.ListenAndServe so
// the cap is actually applied.
func listen(srv *http.Server, maxConns int) (net.Listener, error) {
	l, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		l = &limitListener{
			Listener: l,
			sem:      make(chan struct{}, maxConns),
			closed:   make(chan struct{}),
		}
	}
	return l, nil
}

// limitListener caps the number of simultaneously accepted connections. Accept
// blocks while the cap is reached, so excess peers sit in the kernel backlog
// (and are eventually refused) instead of each costing a goroutine, read and
// write buffer in this process. Equivalent to x/net/netutil.LimitListener,
// inlined to keep the dependency set minimal.
type limitListener struct {
	net.Listener
	sem       chan struct{}
	closeOnce sync.Once
	closed    chan struct{}
}

// acquire takes a slot, or reports false once the listener is closed so a
// blocked Accept cannot outlive Shutdown.
func (l *limitListener) acquire() bool {
	select {
	case <-l.closed:
		return false
	case l.sem <- struct{}{}:
		return true
	}
}

func (l *limitListener) release() { <-l.sem }

func (l *limitListener) Accept() (net.Conn, error) {
	if !l.acquire() {
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		l.release()
		return nil, err
	}
	return &limitConn{Conn: c, release: l.release}, nil
}

func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// limitConn returns its slot to the listener exactly once, on first Close.
type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
