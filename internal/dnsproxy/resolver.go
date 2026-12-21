// Package dnsproxy provides DNS failover within each mapping's selected egress.
package dnsproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucaswren/s2l/internal/dnswire"
	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/speedtest"
)

type Resolver struct {
	mu                  sync.Mutex
	status              model.ResolverStatus
	failures, successes int
	nextProbe           time.Time
	nextRetry           time.Time
	retryActive         bool
	wan                 bool
	probing             bool
	exchangeDoH         func(context.Context, []byte) ([]byte, error)
	exchange            func(context.Context, string, []byte) ([]byte, error)
	dohEndpoint         string
	tcpEndpoint         string
	transport           *http.Transport
	tcp                 *tcpPool
	ctx                 context.Context
	cancel              context.CancelFunc
	closed              bool
	wg                  sync.WaitGroup
}

func New(node model.SocksNode, options model.DNSOptions) *Resolver {
	options = options.WithDefaults()
	return newResolver(node, options.Mode, options.DoHURL, options.TCPAddress)
}

func newResolver(node model.SocksNode, mode, dohURL, tcpAddress string) *Resolver {
	if mode == "" {
		mode = "auto"
	}
	r := &Resolver{wan: node.IsWAN(), status: model.ResolverStatus{Mode: mode, Active: "tcp"}}
	if endpoint, err := url.Parse(dohURL); err == nil {
		r.dohEndpoint = endpoint.Host
	}
	r.tcpEndpoint = tcpAddress
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if mode == "doh" {
		r.status.Active = "doh"
	}
	r.transport = &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, MaxConnsPerHost: 8, MaxIdleConns: 4, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 * 1024,
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 3 * time.Second,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return speedtest.DialNode(ctx, node, addr)
		}}
	// Allow the same burst width as DoH for local WAN. Keep the original
	// session bound for proxies, which may impose per-user limits.
	slots := 4
	if node.IsWAN() {
		slots = 8
	}
	r.tcp = &tcpPool{slots: make(chan struct{}, slots), dial: func(ctx context.Context) (net.Conn, error) {
		return speedtest.DialNode(ctx, node, tcpAddress)
	}}
	r.exchangeDoH = func(ctx context.Context, query []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", dohURL, bytes.NewReader(query))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/dns-message")
		req.Header.Set("Accept", "application/dns-message")
		client := http.Client{Transport: r.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || media != "application/dns-message" || resp.StatusCode != 200 {
			return nil, &speedtest.StageError{Stage: "doh-http-response", Err: errors.New("invalid DoH response")}
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
		if len(body) > 65535 {
			return nil, &speedtest.StageError{Stage: "dns-response", Err: errors.New("DNS response too large")}
		}
		return body, err
	}
	return r
}

func (r *Resolver) Status() model.ResolverStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.RecentFailures = slices.Clone(s.RecentFailures)
	return s
}
func (r *Resolver) Close() {
	r.mu.Lock()
	r.closed = true
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
	if r.tcp != nil {
		r.tcp.close()
	}
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
}

func (r *Resolver) attempt(parent context.Context, method string, query []byte, waiting *atomic.Bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 2500*time.Millisecond)
	defer cancel()
	r.mu.Lock()
	exchange := r.exchange
	r.mu.Unlock()
	var response []byte
	var err error
	stage := "exchange"
	if exchange == nil && method == "tcp" {
		response, err = r.tcp.queryTracked(ctx, query, waiting)
	} else {
		if exchange != nil {
			response, err = exchange(ctx, method, query)
		} else {
			response, err = r.exchangeDoH(ctx, query)
		}
		if err == nil {
			stage = "dns-response"
			err = ValidateResponse(query, response)
		}
	}
	if err != nil && parent.Err() == nil && ctx.Err() != context.Canceled && !errors.Is(err, errTCPPoolWait) {
		var protocolError *speedtest.StageError
		switch {
		case errors.As(err, &protocolError):
			stage = protocolError.Stage
		case errors.Is(ctx.Err(), context.DeadlineExceeded) || isTimeout(err):
			stage = "timeout"
		}
		r.mu.Lock()
		failure := &model.DNSAttemptFailure{At: time.Now(), Stage: stage, SOCKSReply: speedtest.SOCKSReplyCode(err), AuthReply: speedtest.AuthReplyCode(err)}
		var code dnswire.ResponseError
		if errors.As(err, &code) {
			failure.ResponseCode = int(code)
		}
		if method == "doh" {
			if failure.SOCKSReply != 0 {
				r.status.DoHProxyRejections++
			}
			failure.Endpoint = r.dohEndpoint
			r.status.LastDoHFailure = failure
		} else {
			if failure.SOCKSReply != 0 {
				r.status.TCPProxyRejections++
			}
			failure.Endpoint = r.tcpEndpoint
			r.status.LastTCPFailure = failure
		}
		r.mu.Unlock()
	}
	return response, err
}

type attemptErrors struct {
	tcp, doh  error
	retry     string
	recovered bool
}

// Only retry a transport timeout paired with another timeout or a valid
// SERVFAIL. Never replay a policy denial, a malformed answer or a local wait.
func (e attemptErrors) transientPair() bool {
	if errors.Is(e.tcp, errTCPPoolWait) || !isTimeout(e.tcp) {
		return false
	}
	var code dnswire.ResponseError
	return isTimeout(e.doh) || (errors.As(e.doh, &code) && code == 2)
}

func isTimeout(err error) bool {
	var n net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &n) && n.Timeout())
}

// One short, fresh TCP attempt per second per mapping, within the caller's
// deadline. Never compete for an already saturated pool.
func (r *Resolver) reserveRetry(ctx context.Context) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || ctx.Err() != nil {
		return "canceled"
	}
	if r.retryActive || time.Now().Before(r.nextRetry) {
		return "rate-limit"
	}
	select {
	case r.tcp.slots <- struct{}{}:
	default:
		return "pool-full"
	}
	r.retryActive = true
	r.nextRetry = time.Now().Add(time.Second)
	r.wg.Add(1)
	r.status.TCPRetries++
	return ""
}

func (r *Resolver) finishRetry() {
	r.mu.Lock()
	r.retryActive = false
	r.mu.Unlock()
	r.wg.Done()
}

func failureKind(err error) string {
	var timeout *tcpTimeout
	var code dnswire.ResponseError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errTCPPoolWait):
		return "pool-wait"
	case errors.As(err, &code):
		return fmt.Sprintf("rcode-%d", code)
	case errors.As(err, &timeout):
		return timeout.phase + "-timeout"
	case isTimeout(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case speedtest.AuthReplyCode(err) != 0:
		return "auth"
	case speedtest.SOCKSReplyCode(err) != 0:
		return "proxy"
	}
	var staged *speedtest.StageError
	if errors.As(err, &staged) {
		switch staged.Stage {
		case "dns-response", "doh-http-response":
			return staged.Stage
		}
	}
	return "transport"
}

func (r *Resolver) retryBudget(err error) time.Duration {
	// Allow slow recursive lookups only after a verified SERVFAIL. Even
	// with a 300ms hedge and 2.5s attempt this leaves 1.4s of the 6s budget.
	var code dnswire.ResponseError
	if r.wan && errors.As(err, &code) && code == 2 {
		return 1800 * time.Millisecond
	}
	return 800 * time.Millisecond
}

// Start the alternate transport when the preferred one fails or stalls. Both
// still use this mapping's fixed exit. A buffered result channel and a child
// context let the first valid answer win without leaving a blocked sender.
const fallbackDelay = 300 * time.Millisecond

func (r *Resolver) autoAttempt(ctx context.Context, preferred string, query []byte) ([]byte, string, attemptErrors, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		answer []byte
		method string
		err    error
	}
	results := make(chan result, 2)
	var waiting atomic.Bool
	launch := func(method string) {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			results <- result{method: method, err: context.Canceled}
			return
		}
		r.wg.Add(1)
		r.mu.Unlock()
		q := append([]byte(nil), query...)
		go func() {
			defer r.wg.Done()
			a, err := r.attempt(ctx, method, q, &waiting)
			results <- result{answer: a, method: method, err: err}
		}()
	}
	alternate := "tcp"
	if preferred == "tcp" {
		alternate = "doh"
	}
	launch(preferred)
	timer := time.NewTimer(fallbackDelay)
	defer timer.Stop()
	pending, startedBackup := 1, false
	var failures attemptErrors
	startBackup := func() {
		if !startedBackup {
			startedBackup = true
			pending++
			launch(alternate)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil, "", failures, ctx.Err()
		case <-timer.C:
			startBackup()
		case v := <-results:
			pending--
			if v.err == nil {
				if v.method == "doh" && failures.tcp == nil && waiting.Load() {
					failures.tcp = errTCPPoolWait
				}
				return v.answer, v.method, failures, nil
			}
			if v.method == "tcp" {
				failures.tcp = v.err
			} else {
				failures.doh = v.err
			}
			startBackup()
			if pending == 0 {
				if failures.transientPair() {
					failures.retry = r.reserveRetry(ctx)
					if failures.retry != "" {
						return nil, "", failures, v.err
					}
					defer r.finishRetry()
					retryCtx, stop := context.WithTimeout(ctx, r.retryBudget(failures.doh))
					defer stop()
					answer, err := r.tcp.freshQuery(retryCtx, query)
					failures.retry = failureKind(err)
					if err == nil {
						failures.recovered = true
						return answer, "tcp", failures, nil
					}
				}
				return nil, "", failures, v.err
			}
		}
	}
}

func (r *Resolver) Resolve(ctx context.Context, query []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	startedAt := time.Now()
	question, err := dnswire.Question(query)
	if err != nil {
		return nil, err
	}
	if query[2]&0xf8 != 0 {
		return nil, errors.New("only standard DNS queries accepted")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("DNS resolver closed")
	}
	r.status.Queries++
	mode, active, generation := r.status.Mode, r.status.Active, r.status.Switches
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	method := active
	var response []byte
	used := method
	var failures attemptErrors
	if mode == "auto" {
		response, used, failures, err = r.autoAttempt(ctx, method, query)
	} else {
		response, err = r.attempt(ctx, method, query, nil)
		if method == "tcp" {
			failures.tcp = err
		} else {
			failures.doh = err
		}
	}
	// Caller cancellation is not an upstream fault and must not switch resolvers.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if r.ctx.Err() != nil {
		return nil, r.ctx.Err()
	}
	r.mu.Lock()
	if !r.closed && mode == "auto" && generation == r.status.Switches {
		switch {
		case err != nil:
			// Neither transport answered, so there is no usable backup to prefer.
			if method == "doh" {
				r.successes = 0
			} else {
				r.failures = 0
			}
		case used == "tcp":
			if method == "doh" {
				// A valid TCP reply confirms recovery even if DoH was still pending.
				r.notePrimarySuccess()
			} else {
				r.failures = 0
			}
		case failures.tcp != nil && !errors.Is(failures.tcp, errTCPPoolWait):
			if method == "tcp" {
				r.notePrimaryFailure()
			} else {
				r.successes = 0
			}
		case errors.Is(failures.tcp, errTCPPoolWait):
			// Do not add a background probe to an already full local queue.
		case !r.probing && !time.Now().Before(r.nextProbe):
			// DoH answered without a definitive TCP result. Check TCP at a
			// bounded rate, without probing a query already answered by TCP.
			r.probing = true
			r.wg.Add(1)
			go r.probePrimary(append([]byte(nil), query...), generation)
		}
	}
	if err == nil && failures.recovered {
		r.status.TCPRecovered++
	}
	if err == nil && mode == "auto" && used != method {
		r.status.Fallbacks++
		primaryErr := failures.tcp
		if method == "doh" {
			primaryErr = failures.doh
		}
		switch {
		case primaryErr == nil:
			r.status.HedgeWins++
		case errors.Is(primaryErr, errTCPPoolWait):
			r.status.PoolFallbacks++
		default:
			r.status.ErrorFallbacks++
		}
	}
	r.mu.Unlock()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.mu.Lock()
		r.status.Failures++
		now := time.Now()
		record := model.DNSQueryFailure{
			At: now, Type: binary.BigEndian.Uint16(question[len(question)-4:]),
			ElapsedMS: now.Sub(startedAt).Milliseconds(),
			TCP:       failureKind(failures.tcp), DoH: failureKind(failures.doh), Retry: failures.retry,
		}
		history := r.status.RecentFailures
		if len(history) == 8 {
			copy(history, history[1:])
			history = history[:len(history)-1]
		}
		r.status.RecentFailures = append(history, record)
		r.mu.Unlock()
		return nil, fmt.Errorf("DNS forwarding failed")
	}
	return response, nil
}

// notePrimaryFailure is called with mu held.
func (r *Resolver) notePrimaryFailure() {
	r.failures++
	if r.failures >= 2 {
		r.status.Active = "doh"
		r.status.Switches++
		r.successes = 0
		r.nextProbe = time.Now().Add(60 * time.Second)
	}
}

// notePrimarySuccess is called with mu held while DoH is preferred.
func (r *Resolver) notePrimarySuccess() {
	r.successes++
	if r.successes >= 2 {
		r.status.Active = "tcp"
		r.status.Switches++
		r.failures = 0
		r.successes = 0
	}
}

// Recheck the primary in the background; an available backup must not wait for it.
func (r *Resolver) probePrimary(query []byte, generation uint64) {
	defer r.wg.Done()
	_, err := r.attempt(r.ctx, "tcp", query, nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probing = false
	if r.closed || r.ctx.Err() != nil || generation != r.status.Switches {
		return
	}
	r.nextProbe = time.Now().Add(30 * time.Second)
	if errors.Is(err, errTCPPoolWait) {
		return
	}
	if r.status.Active == "tcp" {
		if err != nil {
			r.notePrimaryFailure()
		} else {
			r.failures = 0
		}
		return
	}
	if err != nil {
		r.successes = 0
		return
	}
	r.notePrimarySuccess()
}
