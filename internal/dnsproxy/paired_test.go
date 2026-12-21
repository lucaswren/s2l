package dnsproxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/lucaswren/s2l/internal/model"
)

func pairedFailureResolver() *Resolver {
	r := New(model.SocksNode{Egress: "wan"}, model.DNSOptions{})
	r.exchange = func(ctx context.Context, method string, q []byte) ([]byte, error) {
		if method == "tcp" {
			return nil, context.DeadlineExceeded
		}
		return response(q, 2), nil
	}
	return r
}

func TestWANSlowFreshAnswerAfterSERVFAIL(t *testing.T) {
	r := pairedFailureResolver()
	defer r.Close()
	r.tcp.dial = func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			var n [2]byte
			if _, err := io.ReadFull(b, n[:]); err != nil {
				return
			}
			q := make([]byte, binary.BigEndian.Uint16(n[:]))
			if _, err := io.ReadFull(b, q); err != nil {
				return
			}
			time.Sleep(1050 * time.Millisecond)
			ans := answerA(q)
			binary.BigEndian.PutUint16(n[:], uint16(len(ans)))
			b.Write(append(n[:], ans...))
		}()
		return a, nil
	}
	q, _ := QueryA("slow.example")
	if _, err := r.Resolve(context.Background(), q); err != nil || r.Status().TCPRecovered != 1 || r.Status().Failures != 0 {
		t.Fatalf("valid late answer lost: %v", err)
	}
}

func TestPairedFailureHistoryBoundedAndIndependent(t *testing.T) {
	r := pairedFailureResolver()
	defer r.Close()
	r.tcp.dial = func(context.Context) (net.Conn, error) { return nil, context.DeadlineExceeded }
	q, _ := QueryA("private.example")
	if _, err := r.Resolve(context.Background(), q); err == nil {
		t.Fatal("expected failure")
	}
	initial := r.Status()
	if len(initial.RecentFailures) != 1 {
		t.Fatal(initial)
	}
	first := initial.RecentFailures[0]
	if first.TCP != "timeout" || first.DoH != "rcode-2" || first.Retry != "dial-timeout" || first.Type != 1 {
		t.Fatal(first)
	}
	r.nextRetry = time.Now().Add(time.Hour)
	for i := 2; i <= 10; i++ {
		binary.BigEndian.PutUint16(q[len(q)-4:], uint16(i))
		if _, err := r.Resolve(context.Background(), q); err == nil {
			t.Fatal("expected failure")
		}
	}
	s := r.Status()
	if s.Failures != 10 || len(s.RecentFailures) != 8 || initial.RecentFailures[0] != first {
		t.Fatal(s)
	}
	for i, f := range s.RecentFailures {
		if f.Type != uint16(i+3) || f.Retry != "rate-limit" {
			t.Fatal(f)
		}
	}
	s.RecentFailures[0].TCP = "changed"
	if r.Status().RecentFailures[0].TCP != "timeout" {
		t.Fatal("shared history")
	}
}

func TestRetryBoundedByCallerAndSingleFlight(t *testing.T) {
	r := pairedFailureResolver()
	defer r.Close()
	started := make(chan struct{})
	r.tcp.dial = func(ctx context.Context) (net.Conn, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	q, _ := QueryA("deadline.example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := r.Resolve(ctx, q); done <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("retry not started")
	}
	r.mu.Lock()
	r.nextRetry = time.Time{}
	r.mu.Unlock()
	if _, err := r.Resolve(context.Background(), q); err == nil {
		t.Fatal("unexpected answer")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation ignored")
	}
	s := r.Status()
	if s.Failures != 1 || s.TCPRetries != 1 || len(s.RecentFailures) != 1 || s.RecentFailures[0].Retry != "rate-limit" || len(r.tcp.slots) != 0 {
		t.Fatal(s)
	}
}

func TestTCPTimeoutPhases(t *testing.T) {
	p := tcpPool{slots: make(chan struct{}, 1), dial: func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { defer b.Close(); io.Copy(io.Discard, b) }()
		return a, nil
	}}
	defer p.close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	q, _ := QueryA("timeout.example")
	_, err := p.query(ctx, q)
	if failureKind(err) != "read-timeout" || !isTimeout(err) || failureKind(errTCPPoolWait) != "pool-wait" {
		t.Fatal(err)
	}
}
