package check

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRandomizeSplitDNSHostOrderPreservesUniqueHosts(t *testing.T) {
	hosts := []string{"a.example", "b.example", "c.example", "d.example", "e.example"}
	want := make(map[string]int, len(hosts))
	for _, host := range hosts {
		want[host]++
	}

	randomizeSplitDNSHostOrder(hosts)
	got := make(map[string]int, len(hosts))
	for _, host := range hosts {
		got[host]++
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("randomized hosts changed membership: got %v, want %v", got, want)
	}
}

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

func TestResolveSplitDNSHostsWithRetryRunsOnlyOneSmallerSecondBatch(t *testing.T) {
	var firstCalls, retryCalls sync.Map
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		count, _ := firstCalls.LoadOrStore(host, new(atomic.Int32))
		count.(*atomic.Int32).Add(1)
		if host == "retry.example" {
			return nil, errors.New("temporary DNS failure")
		}
		if host == "empty.example" {
			return nil, nil
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	retryLookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		count, _ := retryCalls.LoadOrStore(host, new(atomic.Int32))
		count.(*atomic.Int32).Add(1)
		if host == "retry.example" {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		}
		return nil, errors.New("still unresolved")
	}
	var prepareCalls atomic.Int32

	resolved, stats := resolveSplitDNSHostsWithRetry(
		[]string{"ok.example", "retry.example", "empty.example", "RETRY.example."},
		2,
		1,
		false,
		lookup,
		retryLookup,
		func() { prepareCalls.Add(1) },
	)

	if stats.total != 3 || stats.firstSuccess != 1 || stats.retryCandidates != 2 || stats.retrySuccess != 1 || stats.finalFailures != 1 {
		t.Fatalf("unexpected two-pass stats: %+v", stats)
	}
	if stats.firstWorkers != 2 || stats.retryWorkers != 1 {
		t.Fatalf("worker counts = (%d,%d), want (2,1)", stats.firstWorkers, stats.retryWorkers)
	}
	if prepareCalls.Load() != 1 {
		t.Fatalf("prepareRetry called %d times, want 1", prepareCalls.Load())
	}
	if got := firstCalls.Load("retry.example").(*atomic.Int32).Load(); got != 1 {
		t.Fatalf("first pass attempts for retry.example = %d, want 1", got)
	}
	if got := retryCalls.Load("retry.example").(*atomic.Int32).Load(); got != 1 {
		t.Fatalf("second pass attempts for retry.example = %d, want 1", got)
	}
	if _, ok := retryCalls.Load("ok.example"); ok {
		t.Fatal("successful first-pass host must not enter second batch")
	}
	if got := resolved["retry.example"]; len(got) != 1 || got[0] != "1.1.1.1" {
		t.Fatalf("retry result = %v", got)
	}
}

func TestResolveSplitDNSHostsWithRetryRetriesFilteredAndPrivateAddresses(t *testing.T) {
	var retryCalls atomic.Int32
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "private.example" {
			return []netip.Addr{netip.MustParseAddr("192.168.1.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111")}, nil
	}
	retryLookup := func(context.Context, string) ([]netip.Addr, error) {
		retryCalls.Add(1)
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	resolved, stats := resolveSplitDNSHostsWithRetry(
		[]string{"ipv6-only.example", "private.example"}, 4, 2, false, lookup, retryLookup, nil,
	)
	if stats.retryCandidates != 2 || stats.retrySuccess != 2 || stats.finalFailures != 0 || retryCalls.Load() != 2 {
		t.Fatalf("filtered addresses should be retried: stats=%+v calls=%d", stats, retryCalls.Load())
	}
	if got := resolved["ipv6-only.example"]; len(got) != 1 || got[0] != "8.8.8.8" {
		t.Fatalf("IPv6-disabled retry result = %v, want [8.8.8.8]", got)
	}
	if got := resolved["private.example"]; len(got) != 1 || got[0] != "8.8.8.8" {
		t.Fatalf("private IP retry result = %v, want [8.8.8.8]", got)
	}
}

func TestResolveSplitDNSHostsWithRetryProgressReportsBriefStages(t *testing.T) {
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "ok.example" {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
		return nil, errors.New("miss")
	}
	retryLookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "retry.example" {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		}
		return nil, errors.New("miss")
	}

	var mu sync.Mutex
	stages := make(map[string][2]int)
	onProgress := func(stepName string, done, total, available int) {
		mu.Lock()
		stages[stepName] = [2]int{done, total}
		mu.Unlock()
	}

	_, stats := resolveSplitDNSHostsWithRetryProgress(
		[]string{"ok.example", "retry.example", "dead.example"},
		2, 2, false, lookup, retryLookup, nil, onProgress,
	)
	if stats.firstSuccess != 1 || stats.retrySuccess != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if got := stages["裂变 DNS 解析"]; got != [2]int{3, 3} {
		t.Fatalf("pass 1 progress = %v, want [3 3]", got)
	}
	if got := stages["裂变 DNS 补充"]; got != [2]int{2, 2} {
		t.Fatalf("pass 2 progress = %v, want [2 2]", got)
	}
}
