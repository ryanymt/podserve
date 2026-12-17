package operator_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanymt/podserve/pkg/operator"
)

// Each connection waits for its own address lookup only: the binary's is a live request to the Kubernetes API, and
// one that hangs must not hold up the connections after it (found in the review of P05 T8).
func TestAHungAddressLookupHoldsUpNoOtherConnection(t *testing.T) {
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
			_, _ = io.WriteString(c, "hello")
			c.Close()
		}
	}()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var lookups atomic.Int32
	hung, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- operator.Forward(ctx, l, func() string {
			if lookups.Add(1) == 1 { // the first lookup hangs until the test ends
				close(hung)
				<-release
			}
			return gateway.Addr().String()
		}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	}()
	defer func() { close(release); cancel(); <-done }()

	first, err := net.DialTimeout("tcp", l.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Fatal("the first connection made no lookup")
	}

	second, err := net.DialTimeout("tcp", l.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	_ = second.SetReadDeadline(time.Now().Add(2 * time.Second))
	if got, err := io.ReadAll(second); string(got) != "hello" {
		t.Errorf("the second connection got %q, %v, while the first one's lookup hangs; want the gateway's hello", got, err)
	}
}
