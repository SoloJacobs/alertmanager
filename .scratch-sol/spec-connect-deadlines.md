# Connect API: timeouts as deadlines, no lifecycle locks

Agreed 2026-12-16. Scope is `api/connect/connect.go` plus the help text of the
Connect flags in `cmd/alertmanager/main.go`.

## Problem

The unary timeout, the stream idle timeout and the stream lifetime run as
`time.AfterFunc` timers that call `rpcLifecycle.terminate`. `API.Shutdown` calls
`terminate` on every RPC in `activeRPCs`. These callbacks run off the handler
goroutine and race with the handler returning, and `http.ResponseController`
must not be used after `ServeHTTP` returns. Hence the mutex, the `finished` flag
and the registry. `unaryTimeoutError` and `normalizeContextError` then translate
context causes into Connect codes, which is error-prone.

## Goal

No locks of our own. Every `http.ResponseController` call happens on the
handler's own goroutines. All limits are connection deadlines and context
deadlines, which `net/http` and `context` enforce themselves.

## Design

### Streams

1. **Idle by pushed deadlines.** After every successful `Send` or `Receive`, set
   both the read and the write deadline to `min(now+idle, start+lifetime)`. Both
   are needed: on HTTP/2 only the write deadline cancels the request, on HTTP/1
   only the read deadline does. Without an idle timeout but with a lifetime, set
   them once at start to `start+lifetime`.

2. **Lifetime by context.** The stream context gets a deadline of
   `start+lifetime` before it reaches connect-go. That ends handlers that wait
   without any I/O (health `Watch`).

3. **Clear before return.** The handler clears both deadlines before returning.
   Otherwise a write deadline leaks into the next request on a reused HTTP/1
   connection, since `http.Server` only resets it when `WriteTimeout` is set.

4. **Metric outcome.** `stream_lifetime_seconds` records
   `outcome="deadline_exceeded"` when the last pushed deadline or the lifetime
   has passed at return. Bidirectional streams may push from two goroutines, so
   the last deadline is an atomic.

### Unary

5. **One hard limit.** The unary timeout bounds the whole RPC, including
   sending the response. At start: request context deadline, read deadline and
   write deadline all `start+timeout`. Both connection deadlines are cleared
   before returning. The current clearing of the read deadline after decode
   goes.

6. **Effective deadline `min(client, server)`.** The deadline is put on the
   request context before connect-go sees it. connect-go derives the client's
   `Connect-Timeout-Ms` / `grpc-timeout` from that context, so a shorter client
   deadline wins and yields a proper `deadline_exceeded`.

7. **`unary_deadline_exceeded_total`** counts RPCs where the server's own
   deadline fired. A parent deadline that expires first must not count
   ("does not count parent deadlines as configured unary timeouts" stays).
   Compare against the server deadline rather than inspecting causes.

8. **Help text.** `--api.connect.unary-timeout` and `Options.UnaryTimeout` say
   the limit includes sending the response.

### Shutdown

9. **Cancel, nothing else.** `API.Shutdown` cancels the context of every
   in-flight RPC, unary and stream, and rejects new RPCs. The API owns a context
   that `Shutdown` cancels, and each RPC links to it with `context.AfterFunc`.
   No registry, and an RPC arriving after `Shutdown` is cancelled immediately.
   How a handler reacts to cancellation is up to the handler.

10. **Bound.** `Shutdown` never touches the connection. A handler blocked
    reading from a stalled client is bounded by the 5s `shutdownTimeout` in
    `app/lifecycle.go`, after which `server.Close()` closes its connection.

### Removed

`rpcLifecycle` (mutex, `finished`, `terminate`, `touch`, `stop`), the idle and
lifetime timers, `activeRPCs` with `registerRPC` / `unregisterRPC`,
`unaryTimeoutError`, `normalizeContextError`. connect-go already maps context
errors returned by handlers to `canceled` / `deadline_exceeded` on the wire
(`connect@v1.21.1/error.go`, `wrapIfContextError`). `observe` and
`internalError` classify raw context errors themselves.

## Why deadlines suffice

Read in the Go 1.27 and connect-go v1.21.1 sources.

- HTTP/2: an expired stream write deadline resets the stream and cancels its
  context, with no write in progress (`net/http/internal/http2/server.go`,
  `onWriteTimeout`, `closeStream`). The read deadline only closes the body.
- HTTP/1: once the request body hit EOF, the server keeps a background read on
  the connection. An expired read deadline fails it and cancels the request
  context (`net/http/server.go`, `backgroundRead`). connect-go reads unary and
  server-stream request bodies to EOF.
- connect-go rejects bidirectional streams over HTTP/1 with 505 before the
  handler runs (`handler.go`), so an unread body is always HTTP/2.

## Behaviour changes

- Successful unary responses are bounded by the timeout. Today a client that
  never reads holds the handler forever.
- Shutdown cancels in-flight unary RPCs as well.
- A handler blocked on a stalled client delays shutdown by up to 5s.
- When the server's own unary limit fires, the client sees `deadline_exceeded`
  or a stream reset (see Research).

## Research: client outcome when the server's unary limit fires

At `start+timeout` the context deadline and the connection deadlines expire at
the same instant. connect-go writing the `deadline_exceeded` status races
`net/http` resetting the stream (HTTP/2, client reports `internal`) or failing
the write (HTTP/1). Only clients without a shorter deadline of their own and a
slow handler are affected. Settle before implementing item 5:

1. What do a connect-go and a grpc-go client without a deadline report, for
   Connect, gRPC and gRPC-Web over HTTP/1.1, h2 and h2c, and how often does
   each outcome occur? Use a handler that blocks until its context is done.
2. Does any outcome leave the client hanging instead of failing promptly?
3. Do the mechanisms in "Why deadlines suffice" hold on Go 1.26, the `go.mod`
   minimum?
4. Is the hard limit acceptable as is, or is a change needed that still ends
   the RPC within the configured timeout?

## Tests

Real `http.Server` over HTTP/1.1 and h2, in `api/connect/connect_test.go`.
`TestRPCLifecycleReadDeadline`, `TestRPCLifecycleStopsIdleTimer` and the
timer-based subtests ("bounds idle streams before the first message is
decoded", "bounds writes when terminating decoded unary RPCs", "releases stream
capacity after lifetime/idle expiration", "normalizes handler and lifecycle
errors") are rewritten against behaviour:

- A waiting `Health/Watch` stream ends after the idle timeout.
- A stream whose client stops reading or sending ends after the idle timeout.
- A stream ends at the lifetime while messages keep flowing.
- `Shutdown` ends waiting streams and in-flight unary RPCs immediately.
- A unary RPC whose client never reads the response ends at the timeout.
- A client deadline shorter than the server timeout yields `deadline_exceeded`.
- A second request on a reused HTTP/1 connection is not hit by a leftover
  deadline.

## Out of scope

- `http.Server` timeouts in `app/app.go` and the 5s `shutdownTimeout`.
- API v2 and its `--web.timeout`.
- Admission limits and message size limits.
