// Package testhttp runs an HTTP server over in-memory connections for tests.
package testhttp

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
)

type Server struct {
	URL       string
	server    *http.Server
	transport *http.Transport
	client    *http.Client
	stopped   chan struct{}
	close     sync.Once
}

func New(t testing.TB, handler http.Handler) *Server {
	t.Helper()
	listener := &listener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	transport := &http.Transport{DialContext: listener.dial}
	s := &Server{
		URL:       "http://localhost",
		server:    &http.Server{Handler: handler},
		transport: transport,
		client:    &http.Client{Transport: transport},
		stopped:   make(chan struct{}),
	}
	go func() {
		defer close(s.stopped)
		_ = s.server.Serve(listener)
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *Server) Client() *http.Client {
	return s.client
}

func (s *Server) Close() {
	s.close.Do(func() {
		s.transport.CloseIdleConnections()
		_ = s.server.Close()
		<-s.stopped
	})
}

type listener struct {
	incoming chan net.Conn
	closed   chan struct{}
	close    sync.Once
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

func (l *listener) Close() error {
	l.close.Do(func() { close(l.closed) })
	return nil
}

func (l *listener) dial(ctx context.Context, _, address string) (net.Conn, error) {
	if address != "localhost:80" {
		return nil, &net.AddrError{Err: "outside test server", Addr: address}
	}
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}
