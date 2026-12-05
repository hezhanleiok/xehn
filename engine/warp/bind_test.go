package warp

import (
	"bytes"
	"errors"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/conn"
)

func TestDeviceBindBatchRoundTripAndClose(t *testing.T) {
	a := newDeviceBind("")
	b := newDeviceBind("")
	fnsA, portA, err := a.Open(0)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	defer a.Close()

	fnsB, portB, err := b.Open(0)
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	defer b.Close()

	if portA == 0 || portB == 0 || len(fnsA) == 0 || len(fnsB) == 0 {
		t.Fatalf("unexpected open state: portA=%d portB=%d fnsA=%d fnsB=%d", portA, portB, len(fnsA), len(fnsB))
	}

	wantBatch := 1
	if runtime.GOOS == "linux" || runtime.GOOS == "android" {
		wantBatch = deviceBatchSize
	}
	if a.BatchSize() != wantBatch {
		t.Fatalf("BatchSize() = %d, want %d", a.BatchSize(), wantBatch)
	}

	epB, err := a.ParseEndpoint(net.JoinHostPort("127.0.0.1", strconv.Itoa(int(portB))))
	if err != nil {
		t.Fatalf("ParseEndpoint: %v", err)
	}

	// Verify v4-mapped IPv6 normalizes cleanly to IPv4.
	mapped, err := a.ParseEndpoint("[::ffff:127.0.0.1]:2408")
	if err != nil || !mapped.DstIP().Is4() {
		t.Fatalf("mapped v4 endpoint did not unmap cleanly: %v, %v", mapped, err)
	}

	payloads := [][]byte{
		[]byte("pkt-0"),
		[]byte("pkt-1"),
		[]byte("pkt-2"),
		[]byte("pkt-3"),
		[]byte("pkt-4"),
	}
	if err := a.Send(payloads, epB); err != nil {
		t.Fatalf("Send batch: %v", err)
	}

	got := make(map[string]bool, len(payloads))
	deadline := time.Now().Add(3 * time.Second)
	for len(got) < len(payloads) && time.Now().Before(deadline) {
		bufs := make([][]byte, a.BatchSize())
		for i := range bufs {
			bufs[i] = make([]byte, 2048)
		}
		sizes := make([]int, len(bufs))
		eps := make([]conn.Endpoint, len(bufs))
		n, rerr := fnsB[0](bufs, sizes, eps)
		if rerr != nil {
			t.Fatalf("receive failed: %v", rerr)
		}
		for i := 0; i < n; i++ {
			msg := string(bufs[i][:sizes[i]])
			if bytes.HasPrefix(bufs[i][:sizes[i]], []byte("pkt-")) {
				got[msg] = true
			}
		}
	}
	if len(got) != len(payloads) {
		t.Fatalf("received %d/%d batch packets: %v", len(got), len(payloads), got)
	}

	// Closing b must unblock fnsB with net.ErrClosed cleanly.
	done := make(chan error, 1)
	go func() {
		bufs := [][]byte{make([]byte, 2048)}
		sizes := []int{0}
		eps := make([]conn.Endpoint, 1)
		_, rerr := fnsB[0](bufs, sizes, eps)
		done <- rerr
	}()
	time.Sleep(30 * time.Millisecond)
	_ = b.Close()
	select {
	case rerr := <-done:
		if !errors.Is(rerr, net.ErrClosed) {
			t.Fatalf("close error = %v, want net.ErrClosed", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("receive did not unblock after Close()")
	}
}
