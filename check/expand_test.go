package check

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveSplitDNSHostsWithDeduplicatesAndCachesFailures(t *testing.T) {
	var calls sync.Map
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		count, _ := calls.LoadOrStore(host, new(atomic.Int32))
		count.(*atomic.Int32).Add(1)
		if host == "failed.example" {
			return nil, errors.New("temporary DNS failure")
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}

	resolved, success, workers := resolveSplitDNSHostsWith(
		[]string{"Example.com", "example.com.", "FAILED.example", "failed.example"},
		16,
		false,
		lookup,
	)

	if workers != 2 {
		t.Fatalf("expected 2 workers for 2 unique hosts, got %d", workers)
	}
	if success != 1 {
		t.Fatalf("expected 1 successful host, got %d", success)
	}
	if _, ok := resolved["failed.example"]; !ok {
		t.Fatal("failed lookup result was not cached")
	}
	if got := calls.Load("example.com").(*atomic.Int32).Load(); got != 1 {
		t.Fatalf("example.com lookup count = %d, want 1", got)
	}
	if got := calls.Load("failed.example").(*atomic.Int32).Load(); got != 1 {
		t.Fatalf("failed.example lookup count = %d, want 1", got)
	}
}

func TestResolveSplitDNSHostsWithBoundedConcurrency(t *testing.T) {
	var active atomic.Int32
	var maxActive atomic.Int32

	lookup := func(_ context.Context, _ string) ([]netip.Addr, error) {
		current := active.Add(1)
		for {
			previous := maxActive.Load()
			if current <= previous || maxActive.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		active.Add(-1)
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}

	hosts := make([]string, 12)
	for i := range hosts {
		hosts[i] = "node-" + strconv.Itoa(i) + ".example"
	}

	_, _, workers := resolveSplitDNSHostsWith(hosts, 4, false, lookup)
	if workers != 4 {
		t.Fatalf("worker count = %d, want 4", workers)
	}
	if got := maxActive.Load(); got < 2 || got > 4 {
		t.Fatalf("observed concurrency = %d, want within [2, 4]", got)
	}
}

func TestResolveSplitDNSHostsWithIPv6Filter(t *testing.T) {
	lookup := func(_ context.Context, _ string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("8.8.8.8"),
			netip.MustParseAddr("2606:4700:4700::1111"),
		}, nil
	}

	resolved, _, _ := resolveSplitDNSHostsWith([]string{"dual.example"}, 8, false, lookup)
	ips := resolved["dual.example"]
	if len(ips) != 1 || ips[0] != "8.8.8.8" {
		t.Fatalf("IPv6-disabled result = %v, want only [8.8.8.8]", ips)
	}
}
