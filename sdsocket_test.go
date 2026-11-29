package sdsocket

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// fakeActivation places the given listeners' sockets at consecutive fds and
// sets the systemd activation environment.
func fakeActivation(t *testing.T, names string, ls ...*net.TCPListener) {
	t.Helper()
	const base = 200
	for i, l := range ls {
		f, err := l.File()
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Dup3(int(f.Fd()), base+i, 0); err != nil {
			t.Fatal(err)
		}
		f.Close()
		l.Close()
	}
	old := listenFDsStart
	listenFDsStart = base
	t.Cleanup(func() { listenFDsStart = old })
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", strconv.Itoa(len(ls)))
	t.Setenv("LISTEN_FDNAMES", names)
}

func tcpListener(t *testing.T) (*net.TCPListener, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l.(*net.TCPListener), l.Addr().String()
}

func clearEnv(t *testing.T) {
	for _, k := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES", "LISTEN_PORT", "NOTIFY_SOCKET"} {
		t.Setenv(k, "")
	}
}

func assertServes(t *testing.T, l net.Listener, addr string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	resp, err := http.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestListenerActivated(t *testing.T) {
	clearEnv(t)
	tl, addr := tcpListener(t)
	fakeActivation(t, "", tl)
	l, err := Listener()
	if err != nil {
		t.Fatal(err)
	}
	assertServes(t, l, addr)
}

func TestListenerWrongPIDFallsBack(t *testing.T) {
	clearEnv(t)
	tl, _ := tcpListener(t)
	fakeActivation(t, "", tl)
	t.Setenv("LISTEN_PID", "1")
	t.Setenv("LISTEN_PORT", "127.0.0.1:0")
	l, err := Listener()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.Addr().(*net.TCPAddr).Port == 0 {
		t.Fatal("expected fallback listener")
	}
}

func TestListenerNoSocket(t *testing.T) {
	clearEnv(t)
	if _, err := Listener(); !errors.Is(err, ErrNoSocket) {
		t.Fatalf("got %v", err)
	}
}

func TestNamedListeners(t *testing.T) {
	clearEnv(t)
	a, addrA := tcpListener(t)
	b1, addrB1 := tcpListener(t)
	b2, addrB2 := tcpListener(t)
	fakeActivation(t, "web:admin:admin", a, b1, b2)
	t.Setenv("LISTEN_METRICS_PORT", "127.0.0.1:0")
	t.Setenv("LISTEN_WEB_PORT", "127.0.0.1:1") // overridden by systemd

	ls, err := Listeners()
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 3 {
		t.Fatalf("got %d listeners: %v", len(ls), ls)
	}
	assertServes(t, ls["web"], addrA)
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Listener = ls["admin"]
	srv.Start()
	for _, addr := range []string{addrB1, addrB2} {
		resp, err := http.Get("http://" + addr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	srv.Close()
	ls["metrics"].Close()
}

func TestNamedListenerFallback(t *testing.T) {
	clearEnv(t)
	t.Setenv("LISTEN_ADMIN_API_PORT", "127.0.0.1:0")
	l, err := NamedListener("admin-api")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if _, err := NamedListener("missing"); !errors.Is(err, ErrNoSocket) {
		t.Fatalf("got %v", err)
	}
}

func TestNotify(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	t.Setenv("NOTIFY_SOCKET", path)

	read := func() string {
		buf := make([]byte, 256)
		conn.SetReadDeadline(time.Now().Add(time.Second))
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}

	readySent = false
	if err := NotReady(); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "READY=1" {
		t.Fatalf("got %q", got)
	}
	if got := read(); got != "STOPPING=1" {
		t.Fatalf("got %q", got)
	}
	if err := NotReady(); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "STOPPING=1" {
		t.Fatalf("got %q", got)
	}
}

// fakeNotifySocket points NOTIFY_SOCKET at a unixgram socket and returns a
// function reading the next message from it.
func fakeNotifySocket(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	notifyMu.Lock()
	readySent = false
	notifyMu.Unlock()
	return func() string {
		t.Helper()
		buf := make([]byte, 256)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}
}

func expectNotify(t *testing.T, read func() string, want string) {
	t.Helper()
	if got := read(); got != want {
		t.Fatalf("notify: got %q, want %q", got, want)
	}
}

// kill sends sig to the test process. Only call it while Serve has its
// handlers installed (i.e. after READY=1 was received), or the test binary dies.
func kill(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
}

func startServe(srv Server, l net.Listener, timeout time.Duration) <-chan error {
	done := make(chan error, 1)
	go func() { done <- Serve(srv, l, timeout) }()
	return done
}

func waitServe(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
		return nil
	}
}

func TestServeCleanShutdown(t *testing.T) {
	clearEnv(t)
	read := fakeNotifySocket(t)
	l, addr := tcpListener(t)

	started := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte("done"))
	})}
	done := startServe(srv, l, 5*time.Second)
	expectNotify(t, read, "READY=1")

	type resp struct {
		body string
		err  error
	}
	respc := make(chan resp, 1)
	go func() {
		r, err := http.Get("http://" + addr)
		if err != nil {
			respc <- resp{err: err}
			return
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		respc <- resp{string(b), err}
	}()
	<-started
	kill(t, syscall.SIGTERM)
	expectNotify(t, read, "STOPPING=1")

	if err := waitServe(t, done); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	r := <-respc
	if r.err != nil || r.body != "done" {
		t.Fatalf("in-flight request: body %q, err %v", r.body, r.err)
	}
}

func TestServeTimeout(t *testing.T) {
	clearEnv(t)
	read := fakeNotifySocket(t)
	l, addr := tcpListener(t)

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})}
	done := startServe(srv, l, 100*time.Millisecond)
	expectNotify(t, read, "READY=1")
	go func() {
		if r, err := http.Get("http://" + addr); err == nil {
			r.Body.Close()
		}
	}()
	<-started
	kill(t, syscall.SIGTERM)
	expectNotify(t, read, "STOPPING=1")

	if err := waitServe(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Serve: got %v, want deadline exceeded", err)
	}
}

func TestServeForced(t *testing.T) {
	clearEnv(t)
	read := fakeNotifySocket(t)
	l, addr := tcpListener(t)

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})}
	done := startServe(srv, l, time.Minute)
	expectNotify(t, read, "READY=1")
	go func() {
		if r, err := http.Get("http://" + addr); err == nil {
			r.Body.Close()
		}
	}()
	<-started
	kill(t, syscall.SIGTERM)
	expectNotify(t, read, "STOPPING=1")
	kill(t, syscall.SIGINT)

	if err := waitServe(t, done); !errors.Is(err, ErrForcedShutdown) {
		t.Fatalf("Serve: got %v, want ErrForcedShutdown", err)
	}
}

type failingServer struct{ err error }

func (f failingServer) Serve(net.Listener) error       { return f.err }
func (f failingServer) Shutdown(context.Context) error { return nil }

func TestServeError(t *testing.T) {
	clearEnv(t)
	read := fakeNotifySocket(t)
	boom := errors.New("boom")
	if err := Serve(failingServer{boom}, nil, time.Second); !errors.Is(err, boom) {
		t.Fatalf("Serve: got %v, want boom", err)
	}
	expectNotify(t, read, "READY=1")
	expectNotify(t, read, "STOPPING=1")

	if err := Serve(failingServer{http.ErrServerClosed}, nil, time.Second); err != nil {
		t.Fatalf("Serve with ErrServerClosed: got %v, want nil", err)
	}
}
