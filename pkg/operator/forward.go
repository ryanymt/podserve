package operator

// forward.go is the TCP forwarder on :8080 (D12, docs/design/operator.md "The forwarder"), behind
// the Service podserve-gateway-proxy: every connection it accepts is relayed to the Gateway's
// address, read again per connection, so a new load balancer is picked up at once.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"time"
)

// dialTimeout is how long dialing the Gateway may take (D12).
const dialTimeout = 10 * time.Second

// Forward accepts TCP connections on l until ctx ends, then closes l and returns nil. For each
// connection it calls target(): "" closes the connection at once and logs NoAddressLog at warn
// level; otherwise it dials target (HOST:PORT; the binary passes the Gateway's address + ":80")
// with a 10 s timeout and copies bytes both ways until either side closes (D12). A failed dial
// is logged and closes the connection.
func Forward(ctx context.Context, l net.Listener, target func() string, log *slog.Logger) error {
	// Closing the listener unblocks Accept when ctx ends.
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()

	for {
		conn, err := l.Accept()
		// The goroutine above unblocks Accept; a context that has ended is why it returned.
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		go relay(conn, target, log)
	}
}

// relay serves one connection: dial the target, then copy both ways until one side closes.
func relay(conn net.Conn, target func() string, log *slog.Logger) {
	defer conn.Close()

	addr := target()
	if addr == "" {
		log.Warn(NoAddressLog)
		return
	}
	up, err := net.DialTimeout("tcp", addr, dialTimeout)
	if err != nil {
		log.Warn("dialing the gateway failed", "addr", addr, "err", err.Error())
		return
	}
	defer up.Close()

	// Both ways until one side closes: closing one side ends the other's copy.
	go func() {
		_, _ = io.Copy(up, conn)
		_ = up.Close()
	}()
	_, _ = io.Copy(conn, up)
}
