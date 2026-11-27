package sdsocket

import (
	"net"
	"os"
	"sync"
)

var (
	notifyMu  sync.Mutex
	readySent bool
)

// Notify sends a raw sd_notify state string (e.g. "STATUS=working") to
// systemd. It is a no-op returning nil when NOTIFY_SOCKET is not set.
func Notify(state string) error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	if path[0] == '@' {
		path = "\x00" + path[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(state))
	return err
}

// Ready tells systemd the service is ready (READY=1). Only needed for
// Type=notify services; harmless otherwise.
func Ready() error {
	notifyMu.Lock()
	defer notifyMu.Unlock()
	return sendReady()
}

func sendReady() error {
	if err := Notify("READY=1"); err != nil {
		return err
	}
	readySent = true
	return nil
}

// NotReady tells systemd the service is no longer ready because it is
// shutting down. If Ready has not been called yet, READY=1 is sent first so
// systemd sees a consistent start-up/shutdown sequence.
//
// systemd has no READY=0 state; "not ready" is expressed as STOPPING=1,
// which is what this function sends.
func NotReady() error {
	notifyMu.Lock()
	defer notifyMu.Unlock()
	if !readySent {
		if err := sendReady(); err != nil {
			return err
		}
	}
	return Notify("STOPPING=1")
}
