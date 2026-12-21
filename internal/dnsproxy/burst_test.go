package dnsproxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucaswren/s2l/internal/model"
)

// Eight different questions start together. Every TCP answer arrives well
// inside the hedge delay, unless local serialization adds a second wave.
func TestWANBurstAvoidsQueueInducedHedges(t *testing.T) {
	r := New(model.SocksNode{Egress: "wan"}, model.DNSOptions{})
	defer r.Close()
	var backups atomic.Int32
	r.exchangeDoH = func(ctx context.Context, q []byte) ([]byte, error) {
		backups.Add(1)
		return answerA(q), nil
	}
	r.tcp.dial = func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			for {
				var n [2]byte
				if _, err := io.ReadFull(b, n[:]); err != nil {
					return
				}
				q := make([]byte, binary.BigEndian.Uint16(n[:]))
				if _, err := io.ReadFull(b, q); err != nil {
					return
				}
				time.Sleep(190 * time.Millisecond)
				ans := answerA(q)
				binary.BigEndian.PutUint16(n[:], uint16(len(ans)))
				if _, err := b.Write(append(n[:], ans...)); err != nil {
					return
				}
			}
		}()
		return a, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		q, _ := QueryA(string(rune('a'+i)) + ".example.com")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Resolve(context.Background(), q); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if backups.Load() != 0 {
		t.Fatalf("unnecessary backup requests: %d", backups.Load())
	}
}

func TestIdleLeaseExpiresWithoutClosingBorrowedSocket(t *testing.T) {
	p := &tcpPool{}
	defer p.close()
	a, b := net.Pipe()
	defer b.Close()
	p.mu.Lock()
	p.parkLocked(a, 0)
	c := p.takeLocked()
	p.parkLocked(c, time.Hour)
	p.mu.Unlock()
	b.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	var buf [1]byte
	if _, e := b.Read(buf[:]); e == nil || !isTimeout(e) {
		t.Fatalf("checked-out socket closed: %v", e)
	}
	p.mu.Lock()
	c = p.takeLocked()
	p.parkLocked(c, 5*time.Millisecond)
	p.mu.Unlock()
	b.SetReadDeadline(time.Now().Add(time.Second))
	if _, e := b.Read(buf[:]); e != io.EOF {
		t.Fatalf("idle socket retained: %v", e)
	}
}

func TestAutoDNSRetryOnlyTransientPair(t *testing.T) {
	for _, code := range []byte{2, 3, 5} {
		r := New(model.SocksNode{Egress: "wan"}, model.DNSOptions{})
		r.exchange = func(ctx context.Context, method string, q []byte) ([]byte, error) {
			if method == "tcp" {
				return nil, context.DeadlineExceeded
			}
			return response(q, code), nil
		}
		var dials atomic.Int32
		r.tcp.dial = func(ctx context.Context) (net.Conn, error) {
			dials.Add(1)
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
				ans := answerA(q)
				binary.BigEndian.PutUint16(n[:], uint16(len(ans)))
				b.Write(append(n[:], ans...))
			}()
			return a, nil
		}
		q, _ := QueryA("example.com")
		_, err := r.Resolve(context.Background(), q)
		s := r.Status()
		if (err != nil) != (code == 5) {
			t.Fatalf("rcode=%d err=%v", code, err)
		}
		switch code {
		case 2:
			if s.TCPRecovered != 1 || s.TCPRetries != 1 || s.Failures != 0 || s.Fallbacks != 0 || s.LastDoHFailure.ResponseCode != 2 {
				t.Fatal(s)
			}
			if _, e := r.Resolve(context.Background(), q); e == nil || r.Status().Failures != 1 || dials.Load() != 1 {
				t.Fatal("retry budget exceeded")
			}
		case 3:
			if s.Fallbacks != 1 || s.ErrorFallbacks != 1 || s.TCPRetries != 0 {
				t.Fatal(s)
			}
		case 5:
			if s.LastDoHFailure.ResponseCode != 5 || s.TCPRetries != 0 || s.Failures != 1 {
				t.Fatal(s)
			}
		}
		r.Close()
	}
}

func TestHedgeWhilePoolFullIsNotUpstreamFailure(t *testing.T) {
	r := New(model.SocksNode{}, model.DNSOptions{})
	defer r.Close()
	for i := 0; i < cap(r.tcp.slots); i++ {
		r.tcp.slots <- struct{}{}
	}
	r.exchangeDoH = func(ctx context.Context, q []byte) ([]byte, error) { return answerA(q), nil }
	q, _ := QueryA("example.com")
	if _, err := r.Resolve(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	s := r.Status()
	if s.PoolFallbacks != 1 || s.LastTCPFailure != nil || s.Fallbacks != 1 || s.HedgeWins != 0 || s.ErrorFallbacks != 0 {
		t.Fatalf("wrong cause: %+v", s)
	}
}

func TestShutdownCancelsFreshRetry(t *testing.T) {
	r := New(model.SocksNode{}, model.DNSOptions{})
	defer r.Close()
	r.exchange = func(ctx context.Context, m string, q []byte) ([]byte, error) { return nil, context.DeadlineExceeded }
	started := make(chan struct{})
	r.tcp.dial = func(ctx context.Context) (net.Conn, error) { close(started); <-ctx.Done(); return nil, ctx.Err() }
	q, _ := QueryA("example.com")
	done := make(chan error, 1)
	go func() { _, err := r.Resolve(context.Background(), q); done <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no retry")
	}
	r.Close()
	if err := <-done; err != context.Canceled || len(r.tcp.slots) > 0 || r.Status().Failures != 0 {
		t.Fatalf("shutdown: %v %+v", err, r.Status())
	}
}
