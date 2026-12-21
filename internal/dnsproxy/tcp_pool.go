package dnsproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucaswren/s2l/internal/speedtest"
)

var errTCPPoolWait = fmt.Errorf("DNS TCP connection pool wait: %w", context.DeadlineExceeded)

// Preserve the I/O phase even when context cancellation closes the socket.
type tcpTimeout struct {
	phase string
	err   error
}

func (e *tcpTimeout) Error() string { return e.phase + ": " + e.err.Error() }
func (e *tcpTimeout) Unwrap() error { return e.err }
func tcpPhaseError(phase string, err error) error {
	if isTimeout(err) {
		return &tcpTimeout{phase: phase, err: err}
	}
	return err
}

// Each leased connection processes one query at a time. The bounded pool is
// private to one mapping and its fixed exit; DNS packets are not cached.
type tcpPool struct {
	mu     sync.Mutex
	idle   []net.Conn
	closed bool
	slots  chan struct{}
	dial   func(context.Context) (net.Conn, error)
}

// Each time a socket is returned to the pool it gets a new lease.
// A timer that races a checkout must never close a borrowed socket.
type idleLease struct {
	net.Conn
	timer *time.Timer
}

func (p *tcpPool) parkLocked(c net.Conn, timeout time.Duration) {
	lease := &idleLease{Conn: c}
	p.idle = append(p.idle, lease)
	lease.timer = time.AfterFunc(timeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for i, item := range p.idle {
			if item == lease {
				last := len(p.idle) - 1
				p.idle[i] = p.idle[last]
				p.idle[last] = nil
				p.idle = p.idle[:last]
				lease.Conn.Close()
				return
			}
		}
	})
}

func (p *tcpPool) takeLocked() net.Conn {
	n := len(p.idle) - 1
	c := p.idle[n]
	p.idle[n] = nil
	p.idle = p.idle[:n]
	if lease, ok := c.(*idleLease); ok {
		lease.timer.Stop()
		return lease.Conn
	}
	return c
}

func (p *tcpPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for len(p.idle) > 0 {
		p.takeLocked().Close()
	}
	p.idle = nil
}
func (p *tcpPool) query(ctx context.Context, q []byte) ([]byte, error) {
	return p.queryTracked(ctx, q, nil)
}
func (p *tcpPool) queryTracked(ctx context.Context, q []byte, waiting *atomic.Bool) ([]byte, error) {
	if waiting != nil {
		waiting.Store(true)
	}
	select {
	case p.slots <- struct{}{}:
		if waiting != nil {
			waiting.Store(false)
		}
		defer func() { <-p.slots }()
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		if err == context.DeadlineExceeded {
			return nil, errTCPPoolWait
		}
		return nil, err
	}
	return p.exchange(ctx, q, false)
}

// Called with a slot already reserved. The extra connection is never
// inserted into the idle pool and uses the same fixed egress dialer.
func (p *tcpPool) freshQuery(ctx context.Context, q []byte) ([]byte, error) {
	defer func() { <-p.slots }()
	return p.exchange(ctx, q, true)
}
func (p *tcpPool) exchange(ctx context.Context, q []byte, fresh bool) ([]byte, error) {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, fmt.Errorf("DNS pool closed")
		}
		var c net.Conn
		if n := len(p.idle); n > 0 && attempt == 0 && !fresh {
			c = p.takeLocked()
		}
		p.mu.Unlock()
		reused := c != nil
		var err error
		if c == nil {
			c, err = p.dial(ctx)
			if err != nil {
				return nil, tcpPhaseError("dial", err)
			}
		}
		stop := context.AfterFunc(ctx, func() { c.Close() })
		deadline := time.Now().Add(3 * time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		phase := "write"
		err = c.SetDeadline(deadline)
		frame := make([]byte, 2+len(q))
		binary.BigEndian.PutUint16(frame, uint16(len(q)))
		copy(frame[2:], q)
		if err == nil {
			_, err = io.Copy(c, bytes.NewReader(frame))
		}
		var size [2]byte
		if err == nil {
			phase = "read"
			_, err = io.ReadFull(c, size[:])
		}
		var answer []byte
		if err == nil {
			answer = make([]byte, binary.BigEndian.Uint16(size[:]))
			_, err = io.ReadFull(c, answer)
		}
		stopped := stop()
		if err == nil && stopped && ctx.Err() == nil {
			if validationErr := ValidateResponse(q, answer); validationErr != nil {
				c.Close()
				return nil, &speedtest.StageError{Stage: "dns-response", Err: validationErr}
			}
			err = c.SetDeadline(time.Time{})
			p.mu.Lock()
			if err == nil && !p.closed && !fresh {
				p.parkLocked(c, 8*time.Second)
			} else {
				c.Close()
			}
			p.mu.Unlock()
			// A valid response remains valid if the peer closes immediately
			// afterwards. Failure to reset its deadline only prevents reuse.
			return answer, nil
		}
		c.Close()
		if ctx.Err() != nil {
			return nil, tcpPhaseError(phase, ctx.Err())
		}
		last = tcpPhaseError(phase, err)
		if !reused {
			break
		} // Only replay an idempotent query after I/O fails on a reused socket.
	}
	if last == nil {
		last = context.Canceled
	}
	return nil, last
}
