package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// syncBuffer is a log sink the nats.go callback goroutine and the test can share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// tokenServer runs a NATS server that only accepts `token`, on `port` (-1 picks a free one).
func tokenServer(t *testing.T, port int, token string) *server.Server {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: port, Authorization: token, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(ns.Shutdown)
	return ns
}

// connectWithToken connects like jiku-go does: endless reconnects and the token asked for again
// on every (re)connect.
func connectWithToken(t *testing.T, url string, token *atomic.Value) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url,
		nats.TokenHandler(func() string { return token.Load().(string) }),
		nats.MaxReconnects(-1), nats.ReconnectWait(20*time.Millisecond), nats.ReconnectJitter(0, 0),
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// A drop the client recovers from is logged and does not stop the service.
func TestWatchBusReconnect(t *testing.T) {
	ns := tokenServer(t, -1, "good")
	port := ns.Addr().(*net.TCPAddr).Port
	var token atomic.Value
	token.Store("good")
	nc := connectWithToken(t, ns.ClientURL(), &token)
	logs := &syncBuffer{}
	closed := watchBus(nc, slog.New(slog.NewTextHandler(logs, nil)))

	ns.Shutdown()
	waitFor(t, "the disconnect log", func() bool { return strings.Contains(logs.String(), "bus disconnected, reconnecting") })
	tokenServer(t, port, "good")
	waitFor(t, "the reconnect", nc.IsConnected)
	waitFor(t, "the reconnect log", func() bool { return strings.Contains(logs.String(), "bus reconnected") })
	if isClosed(closed) {
		t.Fatal("a recovered connection must not signal closed")
	}
}

// The production incident: the bus drops while the token cannot be had (Zitadel being
// upgraded), the reconnect is refused twice with the same authorization error, nats.go closes
// the connection for good and serve has to find out.
func TestWatchBusClosedAfterAuthRefusals(t *testing.T) {
	ns := tokenServer(t, -1, "good")
	port := ns.Addr().(*net.TCPAddr).Port
	var token atomic.Value
	token.Store("good")
	nc := connectWithToken(t, ns.ClientURL(), &token)
	closed := watchBus(nc, slog.New(slog.NewTextHandler(&syncBuffer{}, nil)))

	token.Store("") // what jiku-go's TokenHandler returns when Zitadel does not answer
	ns.Shutdown()
	tokenServer(t, port, "good")
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the closed connection was not signalled")
	}
	err := busClosedError(nc)
	if !errors.Is(err, nats.ErrAuthorization) {
		t.Fatalf("busClosedError = %v, want it to wrap %v", err, nats.ErrAuthorization)
	}
}

// A shutdown's Close() signals closed without logging a reconnect, and a connection closed
// before the watcher was installed is signalled at once.
func TestWatchBusClose(t *testing.T) {
	ns := tokenServer(t, -1, "good")
	var token atomic.Value
	token.Store("good")
	nc := connectWithToken(t, ns.ClientURL(), &token)
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	closed := watchBus(nc, log)
	nc.Close()
	waitFor(t, "the closed signal", func() bool { return isClosed(closed) })
	time.Sleep(50 * time.Millisecond) // let the async disconnect callback run, if any
	if strings.Contains(logs.String(), "reconnecting") {
		t.Fatalf("Close() must not log a reconnect: %s", logs.String())
	}
	if !isClosed(watchBus(nc, log)) {
		t.Fatal("an already closed connection must signal closed")
	}
	if got := busClosedError(nc).Error(); !strings.Contains(got, "will not reconnect") {
		t.Fatalf("busClosedError = %q", got)
	}
}
