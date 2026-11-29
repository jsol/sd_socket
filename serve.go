package sdsocket

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Server is the part of a server that Serve drives. *http.Server satisfies it.
type Server interface {
	Serve(net.Listener) error
	Shutdown(context.Context) error
}

// ErrForcedShutdown is returned by Serve when a second SIGTERM or SIGINT
// arrives while the server is still draining.
var ErrForcedShutdown = errors.New("sdsocket: shutdown forced by second signal")

// Serve runs srv on l and shuts it down gracefully on SIGTERM or SIGINT.
//
// It installs the signal handlers, starts srv.Serve(l) and calls Ready. On the
// first signal it calls NotReady and then srv.Shutdown with a context that
// expires after timeout, so in-flight requests can finish. When Serve returns
// the server has stopped accepting requests and, unless an error says
// otherwise, all in-flight requests are done, so it is safe to close
// databases and other resources the handlers use.
//
// Serve returns nil after a clean shutdown, the Shutdown error (typically
// context.DeadlineExceeded) when the drain exceeds timeout, and
// ErrForcedShutdown when a second signal arrives during the drain; in that
// last case in-flight requests may still be running. If srv.Serve fails
// before any signal arrives, NotReady is called and that error is returned
// (http.ErrServerClosed counts as a clean stop and yields nil).
//
// Errors from Ready and NotReady are ignored: they only fail when
// NOTIFY_SOCKET is set but unusable, and that must not stop the server.
// Serve never calls os.Exit; signal delivery is restored to the default
// before it returns.
func Serve(srv Server, l net.Listener, timeout time.Duration) error {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(l) }()
	Ready()

	select {
	case err := <-serveErr:
		NotReady()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-sigs:
	}

	NotReady()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- srv.Shutdown(ctx) }()

	select {
	case err := <-shutdownErr:
		if err != nil {
			return fmt.Errorf("sdsocket: graceful shutdown: %w", err)
		}
		return nil
	case <-sigs:
		return ErrForcedShutdown
	}
}
