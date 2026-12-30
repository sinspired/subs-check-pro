package check

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/component/trie"
	"github.com/metacubex/mihomo/dns"
)

func TestBuiltInSplitDNSPoolCoversDomesticProviders(t *testing.T) {
	servers := parseSplitDNSNameServers(builtinSplitDNSNameservers)
	probes := make(map[string]splitDNSProbeResult, len(servers))
	for _, server := range servers {
		probes[splitDNSUpstreamKey(server)] = splitDNSProbeResult{reachable: true, latency: time.Millisecond}
	}
	selected := selectSplitDNSProviderServers(servers, probes)
	providers := make(map[string]struct{}, len(selected))
	for _, server := range selected {
		providers[splitDNSProviderKey(server)] = struct{}{}
	}
	for _, name := range []string{"alidns", "dnspod", "114dns", "360dns", "baidu", "cnnic", "volcengine"} {
		if _, ok := providers[name]; !ok {
			t.Errorf("built-in DNS provider %q missing from selected pool", name)
		}
	}
	if len(selected) < 7 {
		t.Fatalf("selected %d providers, want at least 7", len(selected))
	}
}

func TestSelectSplitDNSProviderServersKeepsFastestEndpoint(t *testing.T) {
	servers := []dns.NameServer{
		{Net: "udp", Addr: "223.5.5.5:53"},
		{Net: "udp", Addr: "223.6.6.6:53"},
		{Net: "https", Addr: "https://dns.alidns.com/dns-query"},
		{Net: "udp", Addr: "119.29.29.29:53"},
	}
	probes := map[string]splitDNSProbeResult{
		splitDNSUpstreamKey(servers[0]): {reachable: true, latency: 12 * time.Millisecond},
		splitDNSUpstreamKey(servers[1]): {reachable: true, latency: 5 * time.Millisecond},
		splitDNSUpstreamKey(servers[2]): {reachable: true, latency: 20 * time.Millisecond},
		splitDNSUpstreamKey(servers[3]): {reachable: true, latency: 7 * time.Millisecond},
	}
	selected := selectSplitDNSProviderServers(servers, probes)
	if len(selected) != 2 {
		t.Fatalf("selected %d servers, want one AliDNS and one DNSPod", len(selected))
	}
	var aliFound bool
	for _, server := range selected {
		if splitDNSProviderKey(server) == "alidns" {
			aliFound = true
			if server.Addr != "223.6.6.6:53" {
				t.Fatalf("selected AliDNS endpoint %q, want fastest endpoint", server.Addr)
			}
		}
	}
	if !aliFound {
		t.Fatal("AliDNS provider missing")
	}
}

func TestSelectSplitDNSFissionServersPrefersEncryptedAndUser(t *testing.T) {
	aliUDP := dns.NameServer{Net: "udp", Addr: "223.5.5.5:53"}
	aliDoH := dns.NameServer{Net: "https", Addr: "https://dns.alidns.com/dns-query"}
	userDNS := dns.NameServer{Net: "udp", Addr: "192.168.1.1:53"}
	candidates := []dns.NameServer{userDNS, aliUDP, aliDoH}
	probes := map[string]splitDNSProbeResult{
		splitDNSUpstreamKey(userDNS): {reachable: true, latency: 3 * time.Millisecond},
		splitDNSUpstreamKey(aliUDP):  {reachable: true, latency: 5 * time.Millisecond},
		splitDNSUpstreamKey(aliDoH):  {reachable: true, latency: 40 * time.Millisecond},
	}

	selected, preferred := selectSplitDNSFissionServers(candidates, []dns.NameServer{userDNS}, probes)
	if len(selected) != 2 {
		t.Fatalf("selected %d servers, want userDNS + AliDNS DoH", len(selected))
	}
	if selected[0].Addr != userDNS.Addr || !preferred[0] {
		t.Fatalf("user DNS should come first and be preferred: got %+v pref=%v", selected[0], preferred[0])
	}
	if selected[1].Addr != aliDoH.Addr || !preferred[1] {
		t.Fatalf("encrypted DoH should be preferred over UDP: got %+v pref=%v", selected[1], preferred[1])
	}
}

func TestFilterSplitDNSNameServersRemovesUnreachableServers(t *testing.T) {
	servers := []dns.NameServer{
		{Net: "udp", Addr: "223.5.5.5:53"},
		{Net: "udp", Addr: "8.8.8.8:53"},
		{Net: "udp", Addr: "119.29.29.29:53"},
	}
	probes := map[string]splitDNSProbeResult{
		splitDNSUpstreamKey(servers[0]): {reachable: true},
		splitDNSUpstreamKey(servers[1]): {reachable: false},
		splitDNSUpstreamKey(servers[2]): {reachable: true},
	}
	filtered := filterSplitDNSNameServers(servers, probes)
	if len(filtered) != 2 {
		t.Fatalf("filtered DNS count = %d, want 2", len(filtered))
	}
	for _, server := range filtered {
		if server.Addr == "8.8.8.8:53" {
			t.Fatal("unreachable DNS should be removed")
		}
	}
}

func TestBuildSplitDNSLaneConfigUsesOneProviderAndNoPolicyOverride(t *testing.T) {
	cfg := dns.Config{
		IPv6:    true,
		Default: []dns.NameServer{{Net: "udp", Addr: "223.5.5.5:53"}},
		ProxyServerPolicy: []dns.Policy{{
			Domain:      "+.github.com",
			NameServers: []dns.NameServer{{Net: "udp", Addr: "119.29.29.29:53"}},
		}},
	}
	server := dns.NameServer{Net: "udp", Addr: "114.114.114.114:53"}
	lane := buildSplitDNSLaneConfig(cfg, server)
	if !lane.IPv6 {
		t.Fatal("IPv6 setting must be preserved")
	}
	if len(lane.ProxyServer) != 1 || lane.ProxyServer[0].Addr != server.Addr {
		t.Fatalf("lane ProxyServer = %#v", lane.ProxyServer)
	}
	if len(lane.ProxyServerPolicy) != 0 {
		t.Fatal("policy must be handled by the full Mihomo Resolver, not duplicated into provider lanes")
	}
}

func TestPolicyDomainAlwaysUsesFullMihomoResolver(t *testing.T) {
	var fallbackCalls, laneCalls atomic.Int32
	pool := &splitDNSResolverPool{
		policyTrie: trie.New[int](),
		defaultLookups: []splitDNSLookupFunc{func(context.Context, string) ([]netip.Addr, error) {
			laneCalls.Add(1)
			return []netip.Addr{netip.MustParseAddr("203.0.113.1")}, nil
		}},
		fallbackLookup: func(context.Context, string) ([]netip.Addr, error) {
			fallbackCalls.Add(1)
			return []netip.Addr{netip.MustParseAddr("203.0.113.2")}, nil
		},
	}
	if err := pool.policyTrie.Insert("+.github.com", 0); err != nil {
		t.Fatal(err)
	}
	ips, err := pool.lookupPass(context.Background(), "api.github.com", false)
	if err != nil {
		t.Fatalf("policy lookup failed: %v", err)
	}
	if fallbackCalls.Load() != 1 || laneCalls.Load() != 0 {
		t.Fatalf("policy routing used fallback=%d lane=%d, want fallback=1 lane=0", fallbackCalls.Load(), laneCalls.Load())
	}
	if len(ips) != 1 || ips[0] != netip.MustParseAddr("203.0.113.2") {
		t.Fatalf("policy result = %v", ips)
	}
}

func TestSecondPassUsesDifferentProviderPair(t *testing.T) {
	var laneCalls, fallbackCalls atomic.Int32
	pool := &splitDNSResolverPool{
		defaultNext: atomic.Uint64{},
		defaultLookups: []splitDNSLookupFunc{
			func(context.Context, string) ([]netip.Addr, error) {
				laneCalls.Add(1)
				return nil, errors.New("first provider failed")
			},
			func(context.Context, string) ([]netip.Addr, error) {
				laneCalls.Add(1)
				return nil, errors.New("second provider failed")
			},
			func(context.Context, string) ([]netip.Addr, error) {
				laneCalls.Add(1)
				return []netip.Addr{netip.MustParseAddr("203.0.113.8")}, nil
			},
			func(context.Context, string) ([]netip.Addr, error) {
				laneCalls.Add(1)
				return nil, errors.New("fourth provider should be canceled after a valid answer")
			},
		},
		fallbackLookup: func(context.Context, string) ([]netip.Addr, error) {
			fallbackCalls.Add(1)
			return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
		},
	}
	if _, err := pool.lookupPass(context.Background(), "retry.example", false); err == nil {
		t.Fatal("first provider pair should fail")
	}
	ips, err := pool.lookupPass(context.Background(), "retry.example", true)
	if err != nil {
		t.Fatalf("second provider pair failed: %v", err)
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("full Resolver fallback called %d times, want 0", fallbackCalls.Load())
	}
	if got := laneCalls.Load(); got < 3 || got > 4 {
		t.Fatalf("provider lane calls = %d, want 3 or 4", got)
	}
	if len(ips) != 1 || ips[0].String() != "203.0.113.8" {
		t.Fatalf("retry result = %v", ips)
	}
}

func TestBusyPreferredProviderDoesNotBlockOtherAvailableLanes(t *testing.T) {
	busy := &splitDNSUpstreamHealth{slots: make(chan struct{}, 1)}
	busy.slots <- struct{}{}
	pool := &splitDNSResolverPool{
		defaultLookups: make([]splitDNSLookupFunc, 3),
		preferred:      []bool{true, false, false},
		healthStates:   []*splitDNSUpstreamHealth{busy, {}, {}},
	}
	selected := pool.selectProviderIndexes("balanced.example", false)
	if len(selected) != 2 {
		t.Fatalf("selected %v, want two available providers", selected)
	}
	for _, index := range selected {
		if index == 0 {
			t.Fatalf("busy preferred provider was selected despite available alternatives: %v", selected)
		}
	}
}

func TestTimedOutFirstPassMarksDispatchedProvidersForRetry(t *testing.T) {
	var calls [4]atomic.Int32
	started := make(chan int, 2)
	lookups := make([]splitDNSLookupFunc, len(calls))
	for index := range lookups {
		index := index
		lookups[index] = func(ctx context.Context, _ string) ([]netip.Addr, error) {
			calls[index].Add(1)
			if index < 2 {
				started <- index
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []netip.Addr{netip.MustParseAddr("203.0.113.30")}, nil
		}
	}
	pool := &splitDNSResolverPool{defaultLookups: lookups}

	firstCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	firstDone := make(chan error, 1)
	go func() {
		_, err := pool.lookupProviderPair(firstCtx, "timeout.example", false)
		firstDone <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(250 * time.Millisecond):
			cancel()
			t.Fatal("first-pass provider lookup did not start")
		}
	}
	cancel()
	if err := <-firstDone; err == nil {
		t.Fatal("first provider pair should time out")
	}

	ips, err := pool.lookupProviderPair(context.Background(), "timeout.example", true)
	if err != nil {
		t.Fatalf("retry with unused providers failed: %v", err)
	}
	if len(ips) != 1 || ips[0] != netip.MustParseAddr("203.0.113.30") {
		t.Fatalf("retry result = %v", ips)
	}
	if calls[0].Load() != 1 || calls[1].Load() != 1 {
		t.Fatalf("timed-out providers were incorrectly queried again: calls=(%d,%d)", calls[0].Load(), calls[1].Load())
	}
	if calls[2].Load()+calls[3].Load() == 0 {
		t.Fatal("retry did not dispatch any previously unused provider")
	}
}

func TestProviderAttemptTrackingSupportsMoreThan64Providers(t *testing.T) {
	lookups := make([]splitDNSLookupFunc, 65)
	for index := range lookups {
		lookups[index] = func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("temporary failure")
		}
	}
	pool := &splitDNSResolverPool{defaultLookups: lookups}
	for _, index := range []int{0, 1, 64} {
		pool.markProviderAttempted("many.example", index)
	}
	selected := pool.selectProviderIndexes("many.example", true)
	for _, index := range selected {
		if index == 0 || index == 1 || index == 64 {
			t.Fatalf("already attempted provider %d selected again: %v", index, selected)
		}
	}
	if len(selected) != splitDNSRetryProviders {
		t.Fatalf("selected %d providers, want %d: %v", len(selected), splitDNSRetryProviders, selected)
	}
}

func TestCoolingDownLaneIsNotMarkedAttempted(t *testing.T) {
	cooling := true
	pool := &splitDNSResolverPool{
		defaultLookups: []splitDNSLookupFunc{
			func(context.Context, string) ([]netip.Addr, error) {
				if cooling {
					return nil, errSplitDNSUpstreamCooling
				}
				return []netip.Addr{netip.MustParseAddr("203.0.113.20")}, nil
			},
			func(context.Context, string) ([]netip.Addr, error) {
				return nil, errors.New("second failed")
			},
		},
	}
	if _, err := pool.lookupProviderPair(context.Background(), "cool.example", false); err == nil {
		t.Fatal("expected failure while lane 0 is cooling")
	}
	cooling = false
	ips, err := pool.lookupProviderPair(context.Background(), "cool.example", true)
	if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.20" {
		t.Fatalf("cooling lane should be retried after cooldown: ips=%v err=%v", ips, err)
	}
}

func TestProviderPairWaitsForUsableIPInsteadOfEmptyAnswer(t *testing.T) {
	pool := &splitDNSResolverPool{
		defaultLookups: []splitDNSLookupFunc{
			func(context.Context, string) ([]netip.Addr, error) {
				return nil, nil // NOERROR/NODATA must not win.
			},
			func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
		},
	}
	ips, err := pool.lookupProviderPair(context.Background(), "usable.example", false)
	if err != nil {
		t.Fatalf("provider pair lookup failed: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "203.0.113.10" {
		t.Fatalf("provider pair result = %v", ips)
	}
}

func TestSplitDNSUpstreamHealthUsesFailureThreshold(t *testing.T) {
	state := &splitDNSUpstreamHealth{}
	now := time.Now()
	for i := 0; i < splitDNSFailureThreshold-1; i++ {
		state.markFailure(now)
	}
	if state.coolingDown(now) {
		t.Fatal("upstream cooled down before reaching threshold")
	}
	state.markFailure(now)
	if !state.coolingDown(now.Add(500 * time.Millisecond)) {
		t.Fatal("upstream should cool down after reaching threshold")
	}
	state.markSuccess()
	if state.coolingDown(now) {
		t.Fatal("success should clear cooldown")
	}
}

func TestSplitDNSUpstreamConcurrencyLimit(t *testing.T) {
	health := &splitDNSUpstreamHealth{slots: make(chan struct{}, 1)}
	firstRelease, err := health.tryAcquire(context.Background())
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := health.tryAcquire(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second acquire error = %v, want context.DeadlineExceeded", err)
	}
	firstRelease()
	secondRelease, err := health.tryAcquire(context.Background())
	if err != nil {
		t.Fatalf("acquire after release failed: %v", err)
	}
	secondRelease()
}

func TestSplitDNSLookupErrorsAreRetryableUnlessCanceled(t *testing.T) {
	if !isSplitDNSRetryable(newSplitDNSLookupError(errors.New("temporary DNS error"), true)) {
		t.Fatal("transient DNS error should be retried")
	}
	if isSplitDNSRetryable(newSplitDNSLookupError(context.Canceled, false)) {
		t.Fatal("canceled task must not be retried")
	}
	if isSplitDNSRetryable(resolver.ErrIPNotFound) {
		t.Fatal("definitive DNS miss should not be retried")
	}
	if !isSplitDNSRetryable(newSplitDNSLookupError(errSplitDNSNoUsableIP, true)) {
		t.Fatal("filtered DNS addresses should be retried against other providers")
	}
	mixed := errors.Join(resolver.ErrIPNotFound, errors.New("temporary timeout"))
	if !isSplitDNSRetryable(newSplitDNSLookupError(mixed, true)) {
		t.Fatal("mixed NXDOMAIN and transient provider failures should still be retried")
	}
}
