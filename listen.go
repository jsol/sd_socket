// Package sdsocket helps Go programs use systemd socket activation and
// sd_notify readiness notifications, with environment based fallbacks for
// running outside of systemd.
package sdsocket

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// listenFDsStart is the first file descriptor passed by systemd (SD_LISTEN_FDS_START).
// It is a variable so that tests can override it.
var listenFDsStart = 3

// ErrNoSocket is returned when neither a systemd socket nor a fallback port is available.
var ErrNoSocket = errors.New("sdsocket: no systemd socket and no fallback port configured")

type activatedFD struct {
	fd   int
	name string
}

// activatedFDs returns the file descriptors passed by systemd, or nil when
// the process was not socket activated.
func activatedFDs() ([]activatedFD, error) {
	if pid := os.Getenv("LISTEN_PID"); pid != "" {
		p, err := strconv.Atoi(pid)
		if err != nil {
			return nil, fmt.Errorf("sdsocket: invalid LISTEN_PID %q: %w", pid, err)
		}
		if p != os.Getpid() {
			return nil, nil
		}
	}
	nfds := os.Getenv("LISTEN_FDS")
	if nfds == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(nfds)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("sdsocket: invalid LISTEN_FDS %q", nfds)
	}

	var names []string
	if v := os.Getenv("LISTEN_FDNAMES"); v != "" {
		names = strings.Split(v, ":")
	}

	fds := make([]activatedFD, 0, n)
	for i := 0; i < n; i++ {
		fd := listenFDsStart + i
		syscall.CloseOnExec(fd)
		name := "unknown"
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		fds = append(fds, activatedFD{fd: fd, name: name})
	}
	return fds, nil
}

func fdListener(fd activatedFD) (net.Listener, error) {
	f := os.NewFile(uintptr(fd.fd), fd.name)
	l, err := net.FileListener(f)
	// FileListener dups the descriptor; close our copy either way.
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("sdsocket: fd %d (%s) is not a stream listener: %w", fd.fd, fd.name, err)
	}
	return l, nil
}

// listenPort listens on a port value from the environment. A bare port
// ("8080") listens on all interfaces, anything containing ':' is used as an
// address as-is ("127.0.0.1:8080", "[::1]:8080").
func listenPort(env, value string) (net.Listener, error) {
	addr := value
	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("sdsocket: listen on %s=%q: %w", env, value, err)
	}
	return l, nil
}

// Listener returns the first systemd activated socket (fd 3). When the process
// was not socket activated it falls back to listening on the port given by the
// LISTEN_PORT environment variable. ErrNoSocket is returned if neither exists.
//
// The returned listener can be passed directly to http.Serve or
// (*http.Server).Serve.
func Listener() (net.Listener, error) {
	fds, err := activatedFDs()
	if err != nil {
		return nil, err
	}
	if len(fds) > 0 {
		return fdListener(fds[0])
	}
	if port := os.Getenv("LISTEN_PORT"); port != "" {
		return listenPort("LISTEN_PORT", port)
	}
	return nil, ErrNoSocket
}

// envName converts a socket name to its fallback environment variable,
// e.g. "admin-api" -> "LISTEN_ADMIN_API_PORT".
func envName(name string) string {
	up := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			return r
		default:
			return '_'
		}
	}, name)
	return "LISTEN_" + up + "_PORT"
}

// NamedListener returns the listener for the systemd socket with the given
// name (FileDescriptorName= in the .socket unit). When no such socket was
// passed it falls back to the LISTEN_<NAME>_PORT environment variable, where
// NAME is the upper-cased name with non-alphanumerics replaced by '_'.
// If several sockets share the name they are merged into one listener.
func NamedListener(name string) (net.Listener, error) {
	fds, err := activatedFDs()
	if err != nil {
		return nil, err
	}
	var ls []net.Listener
	for _, fd := range fds {
		if fd.name != name {
			continue
		}
		l, err := fdListener(fd)
		if err != nil {
			closeAll(ls)
			return nil, err
		}
		ls = append(ls, l)
	}
	if len(ls) > 0 {
		return merge(ls), nil
	}
	env := envName(name)
	if port := os.Getenv(env); port != "" {
		return listenPort(env, port)
	}
	return nil, fmt.Errorf("%w: name %q (env %s)", ErrNoSocket, name, env)
}

// Listeners returns all named listeners, keyed by name.
//
// Systemd activated sockets are keyed by their FileDescriptorName (sockets
// sharing a name are merged into one listener). In addition, every
// LISTEN_<NAME>_PORT environment variable whose name is not already provided
// by systemd is opened and keyed by the lower-cased NAME
// (LISTEN_ADMIN_PORT=9090 -> "admin").
func Listeners() (map[string]net.Listener, error) {
	fds, err := activatedFDs()
	if err != nil {
		return nil, err
	}
	grouped := map[string][]net.Listener{}
	var all []net.Listener
	fail := func(err error) (map[string]net.Listener, error) {
		closeAll(all)
		return nil, err
	}
	for _, fd := range fds {
		l, err := fdListener(fd)
		if err != nil {
			return fail(err)
		}
		all = append(all, l)
		grouped[fd.name] = append(grouped[fd.name], l)
	}

	result := make(map[string]net.Listener, len(grouped))
	provided := map[string]bool{}
	for name, ls := range grouped {
		result[name] = merge(ls)
		provided[envName(name)] = true
	}

	for _, kv := range os.Environ() {
		key, value, _ := strings.Cut(kv, "=")
		if key == "LISTEN_PORT" || !strings.HasPrefix(key, "LISTEN_") || !strings.HasSuffix(key, "_PORT") {
			continue
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(key, "LISTEN_"), "_PORT")
		if raw == "" || value == "" || provided[key] {
			continue
		}
		name := strings.ToLower(raw)
		if _, ok := result[name]; ok {
			continue
		}
		l, err := listenPort(key, value)
		if err != nil {
			return fail(err)
		}
		all = append(all, l)
		result[name] = l
	}
	return result, nil
}

func closeAll(ls []net.Listener) {
	for _, l := range ls {
		l.Close()
	}
}

func merge(ls []net.Listener) net.Listener {
	if len(ls) == 1 {
		return ls[0]
	}
	return newMultiListener(ls)
}

// multiListener accepts connections from several listeners at once.
type multiListener struct {
	ls     []net.Listener
	conns  chan net.Conn
	errs   chan error
	done   chan struct{}
	closer sync.Once
}

func newMultiListener(ls []net.Listener) *multiListener {
	m := &multiListener{
		ls:    ls,
		conns: make(chan net.Conn),
		errs:  make(chan error),
		done:  make(chan struct{}),
	}
	for _, l := range ls {
		go m.serve(l)
	}
	return m
}

func (m *multiListener) serve(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			select {
			case m.errs <- err:
			case <-m.done:
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		select {
		case m.conns <- c:
		case <-m.done:
			c.Close()
			return
		}
	}
}

func (m *multiListener) Accept() (net.Conn, error) {
	select {
	case c := <-m.conns:
		return c, nil
	case err := <-m.errs:
		return nil, err
	case <-m.done:
		return nil, net.ErrClosed
	}
}

func (m *multiListener) Close() error {
	var err error
	m.closer.Do(func() {
		close(m.done)
		for _, l := range m.ls {
			if e := l.Close(); e != nil && err == nil {
				err = e
			}
		}
	})
	return err
}

func (m *multiListener) Addr() net.Addr { return m.ls[0].Addr() }
