package operator_test

// Parked spine test (P05 T3) for T8: `git mv` it to pkg/operator/forward_log_test.go, unchanged. The forwarder
// says once that the gateway has no address, and once that it has one again, however many connections come
// (docs/design/operator.md, "The forwarder"). It uses syncBuffer of serve_test.go.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/operator"
)

func TestTheForwarderLogsAChangeOfAddress(t *testing.T) {
	// A gateway that accepts and closes, so that each connection through the forwarder ends by itself.
	gateway, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	go func() {
		for {
			c, err := gateway.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	target := gateway.Addr().String()
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- operator.Forward(ctx, l, func() string { mu.Lock(); defer mu.Unlock(); return target },
			slog.New(slog.NewJSONHandler(logs, nil)))
	}()
	defer func() { cancel(); <-done }()

	connect := func(address string, n int) {
		t.Helper()
		mu.Lock()
		target = address
		mu.Unlock()
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := net.DialTimeout("tcp", l.Addr().String(), 5*time.Second)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.ReadAll(c); err != nil && !strings.Contains(err.Error(), "reset") {
					t.Errorf("the connection should have been closed: %v", err)
				}
			}()
		}
		wg.Wait()
	}
	want := func(when string, missing, back int) {
		t.Helper()
		gotMissing, gotBack := 0, 0
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"`+operator.NoAddressLog+`"`) {
				gotMissing++
			}
			if strings.Contains(line, `"level":"INFO"`) && strings.Contains(line, `"`+operator.AddressLog+`"`) {
				gotBack++
			}
		}
		if gotMissing != missing || gotBack != back {
			t.Errorf("%s: %d times missing, %d times back; want %d, %d\n%s", when, gotMissing, gotBack, missing, back, logs)
		}
	}

	up := target
	connect(up, 5)
	want("an address from the start", 0, 0)
	connect("", 20)
	want("no address, 20 connections", 1, 0)
	connect("", 5)
	want("still none", 1, 0)
	connect(up, 20)
	want("an address again, 20 connections", 1, 1)
	connect("", 1)
	want("none again", 2, 1)
}
