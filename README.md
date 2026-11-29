# sdsocket

`github.com/jsol/sd_socket` — systemd socket activation and readiness
notification for Go, with environment fallbacks for running outside systemd.
No dependencies beyond the standard library.

## Basic: one socket

```go
l, err := sdsocket.Listener() // fd 3 from systemd, else LISTEN_PORT
if err != nil {
	log.Fatal(err)
}
srv := &http.Server{Handler: mux}
// Ready() on start; on SIGTERM/SIGINT: NotReady(), then drain for up to 10s.
if err := sdsocket.Serve(srv, l, 10*time.Second); err != nil {
	log.Print(err)
}
db.Close() // in-flight requests are done here
```

```ini
# app.socket
[Socket]
ListenStream=8080

[Install]
WantedBy=sockets.target
```

```ini
# app.service
[Unit]
Requires=app.socket
After=app.socket

[Service]
Type=notify
ExecStart=/usr/local/bin/app
```

Outside systemd: `LISTEN_PORT=8080 ./app` (or `LISTEN_PORT=127.0.0.1:8080`).

## Advanced: named sockets

```ini
# app.socket
[Socket]
ListenStream=8080
FileDescriptorName=web
ListenStream=9090
FileDescriptorName=admin
```

```go
ls, err := sdsocket.Listeners() // map[name]net.Listener
go http.Serve(ls["admin"], adminMux)
http.Serve(ls["web"], webMux)

// or fetch a single one:
l, err := sdsocket.NamedListener("admin")
```

Fallback env: `LISTEN_<NAME>_PORT`, e.g. `LISTEN_WEB_PORT=8080 LISTEN_ADMIN_PORT=9090`.
Names are upper-cased with non-alphanumerics replaced by `_` (`admin-api` →
`LISTEN_ADMIN_API_PORT`). Env-only sockets appear in `Listeners()` under the
lower-cased name. Multiple systemd sockets sharing a name are merged into one
listener.

## Notifications

- `Ready()` sends `READY=1`.
- `NotReady()` sends `STOPPING=1`, sending `READY=1` first if it was never sent.
- `Notify(state)` sends any raw sd_notify string.

All are no-ops when `NOTIFY_SOCKET` is unset. Use `Type=notify` in the service unit.

## Graceful shutdown

`Serve(srv, l, timeout)` runs any `Server` (`Serve(net.Listener)` +
`Shutdown(context.Context)`, e.g. `*http.Server`) and:

1. installs SIGTERM/SIGINT handlers, starts serving and calls `Ready()`;
2. on the first signal calls `NotReady()` and `srv.Shutdown` with a `timeout`
   deadline, returning `nil` once in-flight requests finish (or the
   `Shutdown` error, e.g. `context.DeadlineExceeded`, on timeout);
3. on a second signal during the drain returns `ErrForcedShutdown` at once.

If the server fails before any signal, `NotReady()` is called and the error
is returned (`http.ErrServerClosed` gives `nil`). `Serve` never calls
`os.Exit`, and default signal handling is restored before it returns, so you
can close databases and other resources afterwards.

Manual `Ready()`/`NotReady()` still works if you manage the lifecycle yourself.
