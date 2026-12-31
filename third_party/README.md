# Patched dependencies

`go-raknet` is github.com/sandertv/go-raknet v1.15.2 without its tests, plus one change.
One goroutine reads for every connection of a listener. It used to wait when a
connection had 4,096 unread packets, so one client could stop the listener for a
whole world. `conn.go` now closes that connection (`internal/chan.go`, `TrySend`).
Connections the proxy dials itself still wait, as before.
Drop the copy and its `replace` in `go.mod` once a release has a fix.
