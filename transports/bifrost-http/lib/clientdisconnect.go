package lib

import (
	"context"
	"crypto/tls"
	"net"
	"syscall"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// DefaultClientDisconnectPollInterval is how often an in-flight request's
// client socket is peeked for a close while the handler is still waiting on
// core (header wait on the upstream, retry backoff). Retries, fallbacks and kept-alive
// unary completions can also check the socket between ticks.
const DefaultClientDisconnectPollInterval = 500 * time.Millisecond

// peekResult is what one non-consuming look at the client socket found.
type peekResult int

const (
	peekAlive        peekResult = iota // nothing to read, socket open
	peekClosed                         // peer sent FIN or RST: the client is gone
	peekUndetermined                   // bytes pending (a pipelined request) or an unsupported socket
)

// startClientDisconnectWatcher cancels the request context when the client
// closes its socket before Bifrost has written anything back.
//
// fasthttp's RequestCtx.Done fires only on server shutdown and the reactive
// cancel in the streaming handlers fires only when an SSE write fails, so a
// client that leaves while core is still waiting on a silent upstream or
// sleeping between retries was invisible (issue #7035). The watcher peeks at
// the socket with MSG_PEEK, which consumes nothing, so it cannot interfere
// with fasthttp's own reads once the handler returns. With a TLS edge a
// graceful close sends close_notify bytes first, which reads as pending data;
// only resets are then detected. Behind a reverse proxy detection depends on
// the proxy closing its upstream connection on client abort.
//
// It is a no-op for sockets that cannot be peeked (fasthttputil.PipeConns,
// net.Pipe, non-unix platforms) and stops as soon as the context ends.
func startClientDisconnectWatcher(conn net.Conn, ctx *schemas.BifrostContext) {
	if !clientDisconnectPeekSupported {
		return
	}
	if tlsConn, ok := conn.(*tls.Conn); ok {
		conn = tlsConn.NetConn()
	}
	socket, ok := conn.(syscall.Conn)
	if !ok {
		return
	}
	// Capture only the socket, never the pooled fasthttp.RequestCtx. Acquire
	// its raw handle lazily so short requests that never peek don't pay for it.
	ctx.SetClientDisconnectProbe(func() bool {
		raw, err := socket.SyscallConn()
		return err == nil && peekClientSocket(raw) == peekClosed
	})
	go func() {
		ticker := time.NewTicker(DefaultClientDisconnectPollInterval)
		defer ticker.Stop()
		var raw syscall.RawConn
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if raw == nil {
				var err error
				raw, err = socket.SyscallConn()
				if err != nil {
					return
				}
			}
			switch peekClientSocket(raw) {
			case peekAlive:
			case peekClosed:
				CancelOnClientDisconnect(ctx, ctx.Cancel)
				return
			default:
				return
			}
		}
	}()
}

// CancelOnClientDisconnect is the cancel to call when the client is found gone. When core kept this
// call running (on_client_disconnect), it marks the client gone instead, so the upstream call
// finishes, its real usage is logged, and core starts no retry or fallback for it.
func CancelOnClientDisconnect(ctx context.Context, cancel context.CancelFunc) {
	if bctx, ok := ctx.(*schemas.BifrostContext); ok {
		if keep, _ := bctx.Value(schemas.BifrostContextKeyCompleteOnClientDisconnect).(bool); keep {
			bctx.SetValue(schemas.BifrostContextKeyClientDisconnected, true)
			return
		}
	}
	cancel()
}
