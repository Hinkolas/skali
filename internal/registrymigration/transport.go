package registrymigration

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

type openForward func(context.Context) (address string, stop func(), err error)

// A Kubernetes port-forward can keep accepting local TCP connections after
// its SPDY session stops opening streams. Give each HTTP connection its own
// forward. Keep-alive still reuses healthy connections, but a reconnect (even
// inside the S3 SDK) cannot be sent back through the same stalled session.
// Keep the signed Host fixed and never proxy or resolve it outside the tunnel.
func forwardTransport(ctx context.Context, host string, open openForward) *http.Transport {
	return &http.Transport{
		MaxConnsPerHost:    4,
		IdleConnTimeout:    60 * time.Second,
		DisableCompression: true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			if addr != host || network != "tcp" {
				return nil, fmt.Errorf("unexpected registry migration destination %s %s", network, addr)
			}
			// net/http can detach a dial from the request that initiated it.
			dialCtx, cancel := context.WithTimeout(dialCtx, 30*time.Second)
			defer cancel()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			stopCancel := context.AfterFunc(ctx, cancel)
			defer stopCancel()
			local, stop, err := open(dialCtx)
			if err != nil {
				return nil, err
			}
			conn, err := (&net.Dialer{}).DialContext(dialCtx, network, local)
			if err != nil {
				stop()
				return nil, err
			}
			return &forwardConn{Conn: conn, stop: sync.OnceFunc(stop)}, nil
		},
	}
}

type forwardConn struct {
	net.Conn
	stop func()
}

func (c *forwardConn) Close() error {
	err := c.Conn.Close()
	c.stop()
	return err
}
