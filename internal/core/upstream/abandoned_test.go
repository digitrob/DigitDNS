package upstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// TestExchangeUDPCancelClosesTheSocket is the regression test for a hedge loser
// that used to sit on the read deadline for the whole pool timeout after the
// winner had already answered. miekg/dns applies the context deadline to the
// socket but never watches Done(), so the cancel alone does nothing; the socket
// close is what makes the loser return immediately.
func TestExchangeUDPCancelClosesTheSocket(t *testing.T) {
	slow := newTestResolver(t, always(answer{silent: true}), nil)
	pool := NewUpstreamPool([]string{slow.addr}, 3*time.Second, false, "")

	msg := new(dns.Msg)
	msg.SetQuestion("example.com.", dns.TypeA)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, _, err := pool.exchangeUDP(ctx, msg, slow.addr)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("cancel took %v; the socket was not closed and the query waited for the pool timeout", elapsed)
	}
}

// TestExchangeUDPDeadlineStillReportsAFailure keeps the other half of the rule:
// a deadline is the upstream's failure, not an abandoned client, and must not be
// rewritten as context.Canceled.
func TestExchangeUDPDeadlineStillReportsAFailure(t *testing.T) {
	slow := newTestResolver(t, always(answer{silent: true}), nil)
	pool := NewUpstreamPool([]string{slow.addr}, 3*time.Second, false, "")

	msg := new(dns.Msg)
	msg.SetQuestion("example.com.", dns.TypeA)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, _, err := pool.exchangeUDP(ctx, msg, slow.addr)
	if err == nil {
		t.Fatal("a silent upstream must not produce a nil error")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("a deadline was reported as an abandoned query: %v", err)
	}
}

// TestHedgedLoserIsNotCountedAsAnError is the dashboard regression: a query the
// pool abandoned because another upstream answered first must not appear in the
// loser's error column or in the timeout counter.
func TestHedgedLoserIsNotCountedAsAnError(t *testing.T) {
	slow := newTestResolver(t, always(answer{silent: true}), nil)
	fast := newTestResolver(t, always(answer{rcode: dns.RcodeSuccess, ip: "127.0.0.1"}), nil)
	order := []string{slow.addr, fast.addr}
	pool := NewUpstreamPool(order, 900*time.Millisecond, false, "")

	msg := new(dns.Msg)
	msg.SetQuestion("example.com.", dns.TypeA)

	resp, _, winner, err := pool.exchangeHedgedOrder(msg, order, 50*time.Millisecond, 900*time.Millisecond, false)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if resp == nil || winner != fast.addr {
		t.Fatalf("winner = %q (resp %v), want %q", winner, resp, fast.addr)
	}

	// The loser returns asynchronously; give its goroutine time to record a
	// (wrong) outcome before checking.
	time.Sleep(200 * time.Millisecond)

	for _, stat := range pool.GetUpstreamStats() {
		if stat.Address != slow.addr {
			continue
		}
		if stat.Errors != 0 || stat.TransportErrors != 0 {
			t.Fatalf("abandoned loser recorded %d errors (%d transport), last %q",
				stat.Errors, stat.TransportErrors, stat.LastError)
		}
	}
	if got := pool.Metrics().Timeouts; got != 0 {
		t.Fatalf("abandoned loser added %d timeouts", got)
	}
}
