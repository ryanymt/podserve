package operator

// forward.go is the TCP forwarder on :8080 (D12, docs/design/operator.md "The forwarder"), behind
// the Service podserve-gateway-proxy: every connection it accepts is relayed to the Gateway's
// address, read again per connection, so a new load balancer is picked up at once.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// dialTimeout is how long dialing the Gateway may take (D12).
const dialTimeout = 10 * time.Second

// Forward accepts TCP connections on l until ctx ends, then closes l and returns nil. For each
// connection it calls target(): "" closes the connection at once; otherwise it dials target
// (HOST:PORT; the binary passes the Gateway's address + ":80") with a 10 s timeout and copies bytes
// both ways until either side closes (D12). A failed dial is logged and closes the connection.
//
// That the Gateway has no address is logged once, at WARN, when it goes missing, and once, at INFO,
// when a connection finds one again — however many connections come in between (D12). What is
// remembered belongs to this call of Forward, so a forwarder that starts with the process logs
// again from the beginning.
func Forward(ctx context.Context, l net.Listener, target func() string, log *slog.Logger) error {
	// Closing the listener unblocks Accept when ctx ends.
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()

	// Whether the last connection found no address: the two lines go out on a change of that. The
	// lookup happens before the lock, since it may block on a request to the API server and each
	// connection must wait for its own lookup only; the comparison, the change and the line are
	// under the mutex, the line too, so the two lines can't swap.
	var mu sync.Mutex
	missing := false
	address := func() string {
		addr := target()
		mu.Lock()
		defer mu.Unlock()
		if addr == "" {
			if !missing {
				missing = true
				log.Warn(NoAddressLog)
			}
			return ""
		}
		if missing {
			missing = false
			log.Info(AddressLog)
		}
		return addr
	}

	for {
		conn, err := l.Accept()
		// The goroutine above unblocks Accept; a context that has ended is why it returned.
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		go relay(conn, address, log)
	}
}

// relay serves one connection: dial the target, then copy both ways until one side closes. Without
// an address it closes at once; the forwarder logs why, once, on the change (D12).
func relay(conn net.Conn, target func() string, log *slog.Logger) {
	defer conn.Close()

	addr := target()
	if addr == "" {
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
