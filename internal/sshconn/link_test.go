package sshconn

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/knownhosts"
)

// vanishing puts a proxy before s, and returns what makes the server
// vanish without a word, as when its router restarts: the connections
// stay open, and nothing passes them any more.
func vanishing(t *testing.T, s *testServer) (vanish func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := s.opts.Server
	s.opts.Server = listener.Addr().String()
	writeFile(t, s.opts.KnownHostsFiles[0], knownhosts.Line([]string{s.opts.Server}, s.hostKey.PublicKey())+"\n")

	var gone atomic.Bool
	over := make(chan struct{})
	pass := func(to, from net.Conn) {
		buf := make([]byte, 4096)
		for {
			n, err := from.Read(buf)
			if gone.Load() {
				<-over
				return
			}
			if err != nil {
				to.Close()
				return
			}
			to.Write(buf[:n])
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			client.(*net.TCPConn).SetReadBuffer(4096) // so that the client's writes soon block
			upstream, err := net.Dial("tcp", server)
			if err != nil {
				client.Close()
				return
			}
			t.Cleanup(func() { client.Close(); upstream.Close() })
			go pass(upstream, client)
			go pass(client, upstream)
		}
	}()
	t.Cleanup(func() { close(over); listener.Close() })
	return func() { gone.Store(true) }
}

// TestLinkCloseAfterServerVanished closes a link whose server vanished
// while the link was sending: its writes block for as long as TCP retries,
// and Close must not wait for them.
func TestLinkCloseAfterServerVanished(t *testing.T) {
	s := startServer(t)
	vanish := vanishing(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // ends the connection even when Close does not
	conn, err := Link(ctx, s.opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	vanish()
	var wrote atomic.Int64
	go func() {
		for chunk := make([]byte, 16<<10); ; wrote.Add(1) {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}()
	for last := int64(-1); last != wrote.Load(); time.Sleep(200 * time.Millisecond) {
		last = wrote.Load()
	}

	closed, ended := make(chan struct{}), make(chan struct{})
	go func() { conn.Close(); close(closed) }()
	go func() { io.Copy(io.Discard, conn); close(ended) }()
	await(t, closed)
	await(t, ended)
}
