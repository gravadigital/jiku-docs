package main

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/nats-io/nats.go"
)

// watchBus logs the bus connection's disconnects and reconnects and returns a channel that is
// closed once the connection is closed for good.
//
// jiku-go reconnects forever, but nats.go still gives up when a reconnect gets the same
// authorization error twice in a row: Zitadel down or restarting while the bus drops (the token
// for the reconnect cannot be minted) or the auth-callout refusing it. The connection is then
// closed and never comes back, and without this the process would stay up with no bus: every
// request to it times out and every call to core fails with "nats: connection closed". serve
// exits instead, so the container's restart policy brings up a fresh connection.
func watchBus(nc *nats.Conn, log *slog.Logger) <-chan struct{} {
	closed := make(chan struct{})
	var once sync.Once
	markClosed := func() { once.Do(func() { close(closed) }) }

	nc.SetDisconnectErrHandler(func(c *nats.Conn, err error) {
		if c.IsClosed() {
			return // Close() also fires this; the closed handler reports it.
		}
		if err == nil {
			log.Warn("bus disconnected, reconnecting")
			return
		}
		log.Warn("bus disconnected, reconnecting", "err", err.Error())
	})
	nc.SetReconnectHandler(func(c *nats.Conn) {
		log.Info("bus reconnected", "server", c.ConnectedUrl())
	})
	nc.SetClosedHandler(func(*nats.Conn) { markClosed() })
	if nc.IsClosed() { // closed before the handler was in place
		markClosed()
	}
	return closed
}

// busClosedError is what serve returns when the bus connection was closed under it.
func busClosedError(nc *nats.Conn) error {
	const msg = "the bus connection was closed and will not reconnect; exiting so the service restarts"
	if err := nc.LastError(); err != nil {
		return fmt.Errorf("%s (last error: %w)", msg, err)
	}
	return errors.New(msg)
}
