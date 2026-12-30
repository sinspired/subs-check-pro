package check

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"net"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/metacubex/mihomo/config"

	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/component/trie"
	"github.com/metacubex/mihomo/dns"
	"github.com/sinspired/subs-check-pro/v3/config"
)

const (
	splitDNSProbeTimeout     = 2500 * time.Millisecond
	splitDNSBaseCooldown     = 1500 * time.Millisecond
	splitDNSUpstreamLimit    = 128
	splitDNSFailureThreshold = 64
	splitDNSProbeConcurrency = 32
)

var (
	errSplitDNSLaneUnavailable = errors.New("裂变 DNS 通道不可用")
	errSplitDNSUpstreamCooling = errors.New("DNS 上游处于临时熔断期")
	errSplitDNSNoUsableIP      = errors.New("DNS 响应没有可用公网地址")

	// 内置候选 DNS：覆盖国内主流 DoH / UDP 与海外纯加密 DoH。
	// 海外内置仅使用 DoH，避免在境内网络中被明文 UDP:53 污染响应误判为可用。
	builtinSplitDNSNameservers = []string{
		// AliDNS
		"https://dns.alidns.com/dns-query",
		"https://223.5.5.5/dns-query",
		"223.5.5.5",
		"223.6.6.6",
		// DNSPod / Tencent
		"https://doh.pub/dns-query",
		"https://1.12.12.12/dns-query",
		"https://120.53.53.53/dns-query",
		"119.29.29.29",
		// 360 Secure DNS
		"https://doh.360.cn/dns-query",
		"101.226.4.6",
		"218.30.118.6",
		"123.125.81.6",
		"140.207.198.6",
		// 114DNS
		"114.114.114.114",
		"114.114.115.115",
		// Baidu Public DNS
		"180.76.76.76",
		// CNNIC SDNS
		"1.2.4.8",
		"210.2.4.8",
		// Volcano Engine PublicDNS
		"180.184.1.1",
		"180.184.2.2",
		// Global Encrypted DoH
		"https://1.1.1.1/dns-query",
		"https://1.0.0.1/dns-query",
		"https://cloudflare-dns.com/dns-query",
		"https://dns.google/dns-query",
		"https://8.8.8.8/dns-query",
		"https://dns.quad9.net/dns-query",
	}

	bootstrapSplitDNSNameservers = []string{
		"223.5.5.5",
		"223.6.6.6",
		"119.29.29.29",
		"114.114.114.114",
		"101.226.4.6",
		"123.125.81.6",
		"180.76.76.76",
		"1.2.4.8",
		"180.184.1.1",
	}
)

type splitDNSUpstreamHealth struct {
	mu         sync.Mutex
	failures   atomic.Uint32
	retryAfter atomic.Int64
	slots      chan struct{}
}

// 每个 DNS 提供商独立信号量限流，槽位满时阻塞等待直到可用或上下文超时，不再直接拒绝。
func (h *splitDNSUpstreamHealth) tryAcquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.slots == nil {
		return func() {}, nil
	}
	select {
	case h.slots <- struct{}{}:
		return func() { <-h.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *splitDNSUpstreamHealth) isBusy() bool {
	return h != nil && h.slots != nil && cap(h.slots) > 0 && len(h.slots) >= cap(h.slots)
}

func (h *splitDNSUpstreamHealth) coolingDown(now time.Time) bool {
	return h != nil && h.retryAfter.Load() > now.UnixNano()
}

func (h *splitDNSUpstreamHealth) markSuccess() {
	h.mu.Lock()
	h.failures.Store(0)
	h.retryAfter.Store(0)
	h.mu.Unlock()
}

func (h *splitDNSUpstreamHealth) markFailure(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.retryAfter.Load() > now.UnixNano() {
		return
	}
	// 仅在连续无成功响应达到较高阈值时短暂降权，防止死链域名触发误熔断。
	failures := h.failures.Add(1)
	if failures < splitDNSFailureThreshold {
		return
	}
	h.failures.Store(0)
	h.retryAfter.Store(now.Add(splitDNSBaseCooldown).UnixNano())
}

// splitDNSProbeResult 记录单个 DNS 上游的预探测结果及响应时间。
type splitDNSProbeResult struct {
	reachable bool
	latency   time.Duration
}

// splitDNSHostAttempts 记录单个域名已经实际派发过的上游。
// bitset 使用 CAS，确保首轮并行派发的多个上游不会互相覆盖记录。
type splitDNSHostAttempts struct {
	mask    atomic.Uint64
	extraMu sync.Mutex
	extra   map[int]struct{}
}

func (a *splitDNSHostAttempts) snapshot(providerCount int) (uint64, map[int]struct{}) {
	mask := a.mask.Load()
	if providerCount <= 64 {
		return mask, nil
	}
	a.extraMu.Lock()
	extra := make(map[int]struct{}, len(a.extra))
	for index := range a.extra {
		extra[index] = struct{}{}
	}
	a.extraMu.Unlock()
	return mask, extra
}

// splitDNSResolverPool 为裂变 DNS 提供多提供商均衡池。
// 域名策略由完整 Mihomo ProxyResolver 原样处理；未命中策略的域名才进入提供商池。
type splitDNSResolverPool struct {
	lanes             []resolver.Resolver
	fallbackLookup    splitDNSLookupFunc
	defaultServers    []dns.NameServer
	defaultLookups    []splitDNSLookupFunc
	preferred         []bool // 用户配置与加密 DoH/DoT 标记为优先通道
	policyTrie        *trie.DomainTrie[int]
	forceFullResolver bool
	providerCount     int
	defaultNext       atomic.Uint64
	preferredNext     atomic.Uint64
	hostAttempts      sync.Map // map[normalized host]*splitDNSHostAttempts
	healthStates      []*splitDNSUpstreamHealth
	fallbacks         atomic.Uint64
	cooldownSkips     atomic.Uint64
}

var activeSplitDNSPool atomic.Pointer[splitDNSResolverPool]

func splitDNSUpstreamKey(server dns.NameServer) string {
	params := make([]string, 0, len(server.Params))
	for key, value := range server.Params {
		params = append(params, key+"="+value)
	}
	sort.Strings(params)
	return strings.Join([]string{
		server.Net,
		server.Addr,
		server.ProxyName,
		strings.Join(params, "&"),
		fmt.Sprint(server.PreferH3),
	}, "|")
}

func parseSplitDNSNameServers(raw []string) []dns.NameServer {
	var result []dns.NameServer
	for _, item := range raw {
		parsed, err := dns.ParseNameServer([]string{strings.TrimSpace(item)})
		if err != nil || len(parsed) == 0 {
			continue
		}
		result = append(result, parsed...)
	}
	return mergeSplitDNSNameServers(result)
}

func mergeSplitDNSNameServers(groups ...[]dns.NameServer) []dns.NameServer {
	seen := make(map[string]struct{})
	var merged []dns.NameServer
	for _, group := range groups {
		for _, server := range group {
			key := splitDNSUpstreamKey(server)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, server)
		}
	}
	return merged
}

func splitDNSNameServerHost(server dns.NameServer) string {
	addr := strings.TrimSpace(server.Addr)
	if addr == "" || strings.EqualFold(server.Net, "system") {
		return ""
	}
	if parsed, err := url.Parse(addr); err == nil && parsed.Hostname() != "" {
		return strings.Trim(parsed.Hostname(), "[]")
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(addr, "[]")
}

func splitDNSNeedsBootstrap(server dns.NameServer) bool {
	host := splitDNSNameServerHost(server)
	if host == "" || strings.EqualFold(host, "system") {
		return false
	}
	return net.ParseIP(host) == nil
}

func isEncryptedSplitDNS(server dns.NameServer) bool {
	switch strings.ToLower(strings.TrimSpace(server.Net)) {
	case "https", "tls", "quic":
		return true
	default:
		return false
	}
}

// probeSplitDNSUpstreamsWithProgress 对每个不同上游只做一次轻量 A 记录探测。
// 校验返回 IP 必须为公网单播地址，过滤劫持或私网响应。
func probeSplitDNSUpstreamsWithProgress(
	servers, bootstrap []dns.NameServer,
	onOneDone func(reachable bool),
) map[string]splitDNSProbeResult {
	servers = mergeSplitDNSNameServers(servers)
	results := make(map[string]splitDNSProbeResult, len(servers))
	if len(servers) == 0 {
		return results
	}

	type probeJob struct {
		index  int
		server dns.NameServer
	}
	jobs := make(chan probeJob, len(servers))
	for i, server := range servers {
		jobs <- probeJob{index: i, server: server}
	}
	close(jobs)

	probed := make([]splitDNSProbeResult, len(servers))
	workers := min(len(servers), splitDNSProbeConcurrency)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for job := range jobs {
				cfg := dns.Config{
					IPv6:    false,
					Default: bootstrap,
					Main:    []dns.NameServer{job.server},
				}
				r := dns.NewResolver(cfg).Resolver
				reachable := false
				if r != nil && r.Invalid() {
					ctx, cancel := context.WithTimeout(context.Background(), splitDNSProbeTimeout)
					started := time.Now()
					for _, host := range []string{"example.com", "www.qq.com"} {
						ips, err := r.LookupIPv4(ctx, host)
						if err == nil && len(filterAndMergeIPs(ips, false, 4)) > 0 {
							reachable = true
							break
						}
						if ctx.Err() != nil {
							break
						}
					}
					cancel()
					if reachable {
						probed[job.index] = splitDNSProbeResult{reachable: true, latency: time.Since(started)}
					}
				}
				if onOneDone != nil {
					onOneDone(reachable)
				}
			}
		})
	}
	wg.Wait()

	for i, server := range servers {
		results[splitDNSUpstreamKey(server)] = probed[i]
	}
	return results
}

func filterSplitDNSNameServers(servers []dns.NameServer, probes map[string]splitDNSProbeResult) []dns.NameServer {
	var filtered []dns.NameServer
	for _, server := range servers {
		if probes[splitDNSUpstreamKey(server)].reachable {
			filtered = append(filtered, server)
		}
	}
	return mergeSplitDNSNameServers(filtered)
}

func countReachableSplitDNSNameServers(probes map[string]splitDNSProbeResult) int {
	count := 0
	for _, result := range probes {
		if result.reachable {
			count++
		}
	}
	return count
}

// splitDNSProviderKey 按提供商归组，避免同一家有多个协议/IP 时获得多倍流量权重。
func splitDNSProviderKey(server dns.NameServer) string {
	value := strings.ToLower(server.Net + "|" + server.Addr)
	for key, param := range server.Params {
		value += "|" + strings.ToLower(key+"="+param)
	}
	switch {
	case strings.Contains(value, "alidns"), strings.Contains(value, "223.5.5.5"), strings.Contains(value, "223.6.6.6"):
		return "alidns"
	case strings.Contains(value, "doh.pub"), strings.Contains(value, "119.29.29.29"),
		strings.Contains(value, "182.254.116.116"), strings.Contains(value, "1.12.12.12"),
		strings.Contains(value, "120.53.53.53"):
		return "dnspod"
	case strings.Contains(value, "114.114.114.114"), strings.Contains(value, "114.114.115.115"):
		return "114dns"
	case strings.Contains(value, "360.cn"), strings.Contains(value, "101.226.4.6"),
		strings.Contains(value, "218.30.118.6"), strings.Contains(value, "123.125.81.6"),
		strings.Contains(value, "140.207.198.6"):
		return "360dns"
	case strings.Contains(value, "180.76.76.76"), strings.Contains(value, "2400:da00::6666"):
		return "baidu"
	case strings.Contains(value, "1.2.4.8"), strings.Contains(value, "210.2.4.8"):
		return "cnnic"
	case strings.Contains(value, "180.184.1.1"), strings.Contains(value, "180.184.2.2"):
		return "volcengine"
	case strings.Contains(value, "8.8.8.8"), strings.Contains(value, "8.8.4.4"), strings.Contains(value, "dns.google"):
		return "google"
	case strings.Contains(value, "1.1.1.1"), strings.Contains(value, "1.0.0.1"), strings.Contains(value, "cloudflare-dns.com"):
		return "cloudflare"
	case strings.Contains(value, "9.9.9.9"), strings.Contains(value, "dns.quad9.net"):
		return "quad9"
	default:
		return "custom:" + splitDNSUpstreamKey(server)
	}
}

// selectSplitDNSProviderServers 每家提供商只取预探测延迟最低的入口（适合引导 UDP DNS 选择）。
func selectSplitDNSProviderServers(servers []dns.NameServer, probes map[string]splitDNSProbeResult) []dns.NameServer {
	type candidate struct {
		server  dns.NameServer
		latency time.Duration
	}
	best := make(map[string]candidate)
	for _, server := range mergeSplitDNSNameServers(servers) {
		probe, ok := probes[splitDNSUpstreamKey(server)]
		if !ok || !probe.reachable {
			continue
		}
		provider := splitDNSProviderKey(server)
		current, exists := best[provider]
		if !exists || probe.latency < current.latency {
			best[provider] = candidate{server: server, latency: probe.latency}
		}
	}
	providers := make([]string, 0, len(best))
	for provider := range best {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	selected := make([]dns.NameServer, 0, len(providers))
	for _, provider := range providers {
		selected = append(selected, best[provider].server)
	}
	return selected
}

// selectSplitDNSFissionServers 为裂变池筛选上游：
// 1. 保留全部探测可用的用户自定义 DNS；
// 2. 内置每家提供商选 1 个入口，优先 DoH/DoT/DoQ 加密通道，其次最低探测延迟；
// 3. 返回选中的列表及每个通道是否属于优先通道（用户配置或加密通道）。
func selectSplitDNSFissionServers(
	candidates, userServers []dns.NameServer,
	probes map[string]splitDNSProbeResult,
) ([]dns.NameServer, []bool) {
	userKeys := make(map[string]struct{}, len(userServers))
	for _, s := range userServers {
		userKeys[splitDNSUpstreamKey(s)] = struct{}{}
	}

	var selected []dns.NameServer
	var preferred []bool
	seenKeys := make(map[string]struct{})
	coveredProviders := make(map[string]bool)

	for _, server := range mergeSplitDNSNameServers(userServers) {
		key := splitDNSUpstreamKey(server)
		if probe, ok := probes[key]; ok && !probe.reachable {
			continue
		} else if !ok && len(probes) > 0 {
			continue
		}
		seenKeys[key] = struct{}{}
		selected = append(selected, server)
		preferred = append(preferred, true)
		coveredProviders[splitDNSProviderKey(server)] = true
	}

	type builtinChoice struct {
		server    dns.NameServer
		encrypted bool
		latency   time.Duration
	}
	bestBuiltin := make(map[string]builtinChoice)
	for _, server := range mergeSplitDNSNameServers(candidates) {
		key := splitDNSUpstreamKey(server)
		if _, isUser := userKeys[key]; isUser {
			continue
		}
		probe, ok := probes[key]
		if !ok || !probe.reachable {
			continue
		}
		provider := splitDNSProviderKey(server)
		if coveredProviders[provider] {
			continue
		}
		enc := isEncryptedSplitDNS(server)
		current, exists := bestBuiltin[provider]
		if !exists || (enc && !current.encrypted) || (enc == current.encrypted && probe.latency < current.latency) {
			bestBuiltin[provider] = builtinChoice{
				server:    server,
				encrypted: enc,
				latency:   probe.latency,
			}
		}
	}

	providers := make([]string, 0, len(bestBuiltin))
	for provider := range bestBuiltin {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		choice := bestBuiltin[provider]
		key := splitDNSUpstreamKey(choice.server)
		if _, exists := seenKeys[key]; exists {
			continue
		}
		seenKeys[key] = struct{}{}
		selected = append(selected, choice.server)
		preferred = append(preferred, choice.encrypted)
	}
	return selected, preferred
}

// 每个 lane 只配置一个默认上游；策略域名不会进入 lane，而由完整 Mihomo Resolver 处理。
func buildSplitDNSLaneConfig(cfg dns.Config, server dns.NameServer) dns.Config {
	return dns.Config{
		IPv6:        cfg.IPv6,
		Default:     cfg.Default,
		ProxyServer: []dns.NameServer{server},
	}
}

func installSplitDNSResolverPool(
	cfg dns.Config,
	fallback resolver.Resolver,
	candidates []dns.NameServer,
	userServers []dns.NameServer,
	probes map[string]splitDNSProbeResult,
) {
	activeSplitDNSPool.Store(nil)
	providers, preferredFlags := selectSplitDNSFissionServers(candidates, userServers, probes)
	pool := &splitDNSResolverPool{
		policyTrie:     trie.New[int](),
		providerCount:  len(providers),
		defaultServers: make([]dns.NameServer, 0, len(providers)),
		preferred:      make([]bool, 0, len(providers)),
	}
	if fallback != nil && fallback.Invalid() {
		pool.fallbackLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return resolver.LookupIPWithResolver(ctx, host, fallback)
		}
	}

	// 自定义 Matcher 或无法表达为普通域名 Trie 的策略，全部交给 Mihomo 原生 Resolver。
	for i, policy := range cfg.ProxyServerPolicy {
		if policy.Matcher != nil {
			pool.forceFullResolver = true
			break
		}
		if len(policy.NameServers) == 0 {
			continue
		}
		if err := pool.policyTrie.Insert(policy.Domain, i); err != nil {
			pool.forceFullResolver = true
			break
		}
	}

	if !pool.forceFullResolver {
		for idx, server := range providers {
			laneResolvers := dns.NewResolver(buildSplitDNSLaneConfig(cfg, server))
			if laneResolvers.ProxyResolver == nil || !laneResolvers.ProxyResolver.Invalid() {
				continue
			}
			lane := resolver.Resolver(laneResolvers.ProxyResolver)
			pool.lanes = append(pool.lanes, lane)
			pool.defaultServers = append(pool.defaultServers, server)
			pool.preferred = append(pool.preferred, preferredFlags[idx])
			pool.healthStates = append(pool.healthStates, &splitDNSUpstreamHealth{
				slots: make(chan struct{}, splitDNSUpstreamLimit),
			})
		}
		if len(pool.lanes) > 0 {
			pool.defaultLookups = pool.buildLookups(pool.defaultServers, pool.healthStates)
			pool.providerCount = len(pool.lanes)
		} else {
			pool.forceFullResolver = true
		}
	}

	if pool.fallbackLookup == nil && (pool.forceFullResolver || len(pool.lanes) == 0) {
		return
	}
	activeSplitDNSPool.Store(pool)
	slog.Info("裂变 DNS 就绪", "提供商", pool.providerCount, "可用上游", countReachableSplitDNSNameServers(probes))
}

type splitDNSLookupFunc func(context.Context, string) ([]netip.Addr, error)

type splitDNSRoute struct {
	lookups []splitDNSLookupFunc
	policy  bool
}

func (p *splitDNSResolverPool) routeForHost(host string) splitDNSRoute {
	if p.policyTrie != nil && p.policyTrie.Search(normalizeSplitHost(host)) != nil {
		return splitDNSRoute{policy: true}
	}
	return splitDNSRoute{lookups: p.defaultLookups}
}

func (p *splitDNSResolverPool) lookupPass(ctx context.Context, host string, retry bool) ([]netip.Addr, error) {
	route := p.routeForHost(host)
	if p.forceFullResolver || route.policy || len(route.lookups) == 0 {
		return p.lookupWithFullResolver(ctx, host)
	}
	return p.lookupProviderPair(ctx, host, retry)
}

func (p *splitDNSResolverPool) lookupWithFullResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	if p.fallbackLookup == nil {
		return nil, newSplitDNSLookupError(errors.New("Mihomo DNS Resolver 不可用"), true)
	}
	p.fallbacks.Add(1)
	addrs, err := p.fallbackLookup(ctx, host)
	if err == nil && len(filterAndMergeIPs(addrs, config.GlobalConfig.EnableIPv6, max(maxProxyIPFissionIPs, maxServerSplitIPs))) == 0 {
		err = resolver.ErrIPNotFound
	}
	if err != nil {
		return nil, newSplitDNSLookupError(err, !errors.Is(err, context.Canceled) && !isDefinitiveSplitDNSMiss(err))
	}
	return addrs, nil
}

func (p *splitDNSResolverPool) laneState(index int) *splitDNSUpstreamHealth {
	if index < 0 || index >= len(p.healthStates) {
		return nil
	}
	return p.healthStates[index]
}

// selectProviderIndexes 为单个域名选择本轮要查询的 DNS 提供商：
// - 首轮：选 2 家，若有优先通道（用户配置/加密 DoH）则必含 1 家；
// - 二轮：排除首轮实际查询过的通道，选最多 3 家，优先从未试过的加密/用户通道挑选；
// - 自动避开冷却中或满载通道；全部冷却时允许回退使用，避免直接空转失败。
func (p *splitDNSResolverPool) selectProviderIndexes(host string, retry bool) []int {
	count := len(p.defaultLookups)
	if count == 0 {
		return nil
	}
	var usedMask uint64
	var used map[int]struct{}
	if previous, ok := p.hostAttempts.Load(host); ok {
		if attempts, ok := previous.(*splitDNSHostAttempts); ok {
			usedMask, used = attempts.snapshot(count)
		}
	}
	usedCount := bits.OnesCount64(usedMask) + len(used)
	if retry && usedCount >= count {
		return nil
	}

	target := min(splitDNSProvidersPerPass, count-usedCount)
	if retry {
		target = min(splitDNSRetryProviders, count-usedCount)
	}
	if target <= 0 {
		return nil
	}

	now := time.Now()
	selected := make([]int, 0, target)
	var pickedMask uint64
	var picked map[int]struct{}
	if count > 64 {
		picked = make(map[int]struct{}, target)
	}
	isUsed := func(index int) bool {
		if index < 64 {
			return usedMask&(uint64(1)<<uint(index)) != 0
		}
		_, exists := used[index]
		return exists
	}
	isPicked := func(index int) bool {
		if count <= 64 {
			return pickedMask&(uint64(1)<<uint(index)) != 0
		}
		_, exists := picked[index]
		return exists
	}
	markPicked := func(index int) {
		if count <= 64 {
			pickedMask |= uint64(1) << uint(index)
			return
		}
		picked[index] = struct{}{}
	}

	pickFrom := func(onlyPreferred, skipCooling, skipBusy bool, cursor *atomic.Uint64, limit int) {
		if len(selected) >= limit {
			return
		}
		start := int((cursor.Add(1) - 1) % uint64(count))
		for offset := 0; offset < count && len(selected) < limit; offset++ {
			index := (start + offset) % count
			if isUsed(index) {
				continue
			}
			if isPicked(index) {
				continue
			}
			if onlyPreferred && (index >= len(p.preferred) || !p.preferred[index]) {
				continue
			}
			state := p.laneState(index)
			if skipCooling && state.coolingDown(now) {
				continue
			}
			if skipBusy && state.isBusy() {
				continue
			}
			markPicked(index)
			selected = append(selected, index)
		}
	}

	hasPreferred := len(p.preferred) == count
	if hasPreferred {
		// 优先使用空闲的用户配置 / 加密通道；若这些通道已满载，先让其他空闲上游分担，
		// 不要为了“优先”把所有域名持续排进同一批繁忙通道。
		preferredLimit := target
		if !retry {
			preferredLimit = 1
		}
		pickFrom(true, true, true, &p.preferredNext, preferredLimit)
	}
	// 先使用所有未尝试、未熔断且有空闲槽位的通道，再退化到繁忙通道，最后才使用冷却通道。
	pickFrom(false, true, true, &p.defaultNext, target)
	pickFrom(false, true, false, &p.defaultNext, target)
	pickFrom(false, false, false, &p.defaultNext, target)

	return selected
}

func (p *splitDNSResolverPool) hostAttemptSet(host string) *splitDNSHostAttempts {
	value, _ := p.hostAttempts.LoadOrStore(host, &splitDNSHostAttempts{})
	attempts, _ := value.(*splitDNSHostAttempts)
	return attempts
}

func (p *splitDNSResolverPool) markProviderAttempted(host string, index int) {
	if index < 0 {
		return
	}
	attempts := p.hostAttemptSet(host)
	if index < 64 {
		bit := uint64(1) << uint(index)
		for {
			previous := attempts.mask.Load()
			if previous&bit != 0 || attempts.mask.CompareAndSwap(previous, previous|bit) {
				return
			}
		}
	}
	attempts.extraMu.Lock()
	if attempts.extra == nil {
		attempts.extra = make(map[int]struct{})
	}
	attempts.extra[index] = struct{}{}
	attempts.extraMu.Unlock()
}

func (p *splitDNSResolverPool) unmarkProviderAttempted(host string, index int) {
	if index < 0 {
		return
	}
	value, ok := p.hostAttempts.Load(host)
	if !ok {
		return
	}
	attempts, ok := value.(*splitDNSHostAttempts)
	if !ok {
		return
	}
	if index < 64 {
		bit := uint64(1) << uint(index)
		for {
			previous := attempts.mask.Load()
			if previous&bit == 0 || attempts.mask.CompareAndSwap(previous, previous&^bit) {
				return
			}
		}
	}
	attempts.extraMu.Lock()
	delete(attempts.extra, index)
	attempts.extraMu.Unlock()
}

type splitDNSProviderResult struct {
	index int
	addrs []netip.Addr
	err   error
}

// lookupProviderPair 并行查询选中的多家提供商，只有返回可用 IP 的响应才能胜出。
func (p *splitDNSResolverPool) lookupProviderPair(ctx context.Context, host string, retry bool) ([]netip.Addr, error) {
	indexes := p.selectProviderIndexes(host, retry)
	if len(indexes) == 0 {
		return p.lookupWithFullResolver(ctx, host)
	}

	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan splitDNSProviderResult, len(indexes))
	for _, index := range indexes {
		lookup := p.defaultLookups[index]
		if lookup == nil {
			results <- splitDNSProviderResult{index: index, err: errSplitDNSLaneUnavailable}
			continue
		}
		// 先记录已派发上游：父任务可能先超时退出结果收集，不能因此丢失首轮尝试记录。
		p.markProviderAttempted(host, index)
		go func(index int, lookup splitDNSLookupFunc) {
			addrs, err := lookup(queryCtx, host)
			// 冷却/通道不可用代表没有实际发起 DNS 查询，保留该通道供后续补充尝试。
			if errors.Is(err, errSplitDNSUpstreamCooling) || errors.Is(err, errSplitDNSLaneUnavailable) {
				p.unmarkProviderAttempted(host, index)
			}
			results <- splitDNSProviderResult{index: index, addrs: addrs, err: err}
		}(index, lookup)
	}

	ipLimit := max(maxProxyIPFissionIPs, maxServerSplitIPs)
	var failures []error
	retryable := false
	for range indexes {
		select {
		case result := <-results:
			usable := len(filterAndMergeIPs(result.addrs, config.GlobalConfig.EnableIPv6, ipLimit)) > 0
			if result.err == nil && usable {
				return result.addrs, nil
			}
			if result.err == nil {
				if len(result.addrs) == 0 {
					result.err = resolver.ErrIPNotFound
				} else {
					// 有 DNS 地址但全部是 IPv6（当前禁用）、私网或 FakeIP，
					// 仍应给其他上游机会返回可用公网地址。
					result.err = errSplitDNSNoUsableIP
				}
			}
			if result.err != nil {
				failures = append(failures, result.err)
				// 明确的 NXDOMAIN / 无可用 IP 不值得继续询问更多上游；
				// 临时故障、超时、冷却或不可用通道仍允许补充轮尝试其他上游。
				if !isDefinitiveSplitDNSMiss(result.err) {
					retryable = true
				}
			}
		case <-ctx.Done():
			return nil, newSplitDNSLookupError(ctx.Err(), errors.Is(ctx.Err(), context.DeadlineExceeded))
		}
	}
	if len(failures) == 0 {
		failures = append(failures, errors.New("没有 DNS 上游返回可用 IP"))
	}
	return nil, newSplitDNSLookupError(errors.Join(failures...), retryable)
}

type splitDNSLookupError struct {
	cause     error
	retryable bool
}

func (e *splitDNSLookupError) Error() string { return e.cause.Error() }
func (e *splitDNSLookupError) Unwrap() error { return e.cause }

func newSplitDNSLookupError(err error, retryable bool) error {
	if err == nil {
		return nil
	}
	return &splitDNSLookupError{cause: err, retryable: retryable}
}

// isDefinitiveSplitDNSMiss 判断 DNS 已明确确认不存在可用记录的结果。
// 这类失败无需再轮询更多公共上游；网络超时、SERVFAIL 等仍应补充重试。
func isDefinitiveSplitDNSMiss(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, resolver.ErrIPNotFound) {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func isSplitDNSRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var lookupErr *splitDNSLookupError
	if errors.As(err, &lookupErr) {
		// 生产 Resolver 会基于所有并发上游的结果汇总 retryable，
		// 即使 errors.Join 同时包含 NXDOMAIN 和临时错误，也应尊重该汇总结论。
		return lookupErr.retryable
	}
	return !isDefinitiveSplitDNSMiss(err)
}

func (p *splitDNSResolverPool) buildLookups(
	servers []dns.NameServer,
	health []*splitDNSUpstreamHealth,
) []splitDNSLookupFunc {
	lookups := make([]splitDNSLookupFunc, len(servers))
	for index := range servers {
		index := index
		state := health[index]
		lookups[index] = func(ctx context.Context, host string) ([]netip.Addr, error) {
			if index >= len(p.lanes) || p.lanes[index] == nil || !p.lanes[index].Invalid() {
				p.unmarkProviderAttempted(host, index)
				return nil, errSplitDNSLaneUnavailable
			}
			if state.coolingDown(time.Now()) {
				p.cooldownSkips.Add(1)
				p.unmarkProviderAttempted(host, index)
				return nil, errSplitDNSUpstreamCooling
			}
			release, err := state.tryAcquire(ctx)
			if err != nil {
				p.unmarkProviderAttempted(host, index)
				return nil, err
			}
			defer release()

			addrs, err := resolver.LookupIPWithResolver(ctx, host, p.lanes[index])
			if err == nil && len(addrs) > 0 {
				state.markSuccess()
				return addrs, nil
			}
			if err == nil {
				err = resolver.ErrIPNotFound
			}
			if errors.Is(err, resolver.ErrIPNotFound) {
				state.markSuccess()
			} else if !errors.Is(err, context.Canceled) {
				state.markFailure(time.Now())
			}
			return nil, err
		}
	}
	return lookups
}

func lookupSplitDNSHost(ctx context.Context, host string) ([]netip.Addr, error) {
	pool := activeSplitDNSPool.Load()
	if pool == nil {
		r := splitDNSFallbackResolver()
		if r == nil || !r.Invalid() {
			return nil, fmt.Errorf("Mihomo DNS Resolver 尚未初始化")
		}
		return resolver.LookupIPWithResolver(ctx, host, r)
	}
	return pool.lookupPass(ctx, host, false)
}

func lookupSplitDNSHostRetry(ctx context.Context, host string) ([]netip.Addr, error) {
	pool := activeSplitDNSPool.Load()
	if pool == nil {
		return lookupSplitDNSHost(ctx, host)
	}
	return pool.lookupPass(ctx, host, true)
}

func splitDNSPoolStats() (providers int, fallbacks, cooldownSkips uint64) {
	pool := activeSplitDNSPool.Load()
	if pool == nil {
		return 0, 0, 0
	}
	providers = len(pool.defaultLookups)
	if providers == 0 {
		providers = pool.providerCount
	}
	return providers, pool.fallbacks.Load(), pool.cooldownSkips.Load()
}

// SetupMihomoDNS 先探测当前网络可达的 DNS，再初始化 Mihomo 和裂变专用提供商池。
func SetupMihomoDNS() {
	activeSplitDNSPool.Store(nil)
	resolver.DisableIPv6 = !config.GlobalConfig.EnableIPv6

	hasCustom := len(config.GlobalConfig.NameServer) > 0 ||
		len(config.GlobalConfig.ProxyServerNameserver) > 0 ||
		len(config.GlobalConfig.ProxyServerNameserverPolicy) > 0
	needFission := config.GlobalConfig.ProxyIPSplit || config.GlobalConfig.ServerSplit
	if !hasCustom && !needFission {
		return
	}

	cfg := dns.Config{IPv6: config.GlobalConfig.EnableIPv6}
	configuredMain := parseSplitDNSNameServers(config.GlobalConfig.NameServer)
	configuredProxy := parseSplitDNSNameServers(config.GlobalConfig.ProxyServerNameserver)
	userServers := mergeSplitDNSNameServers(configuredProxy, configuredMain)

	var builtinServers []dns.NameServer
	if needFission || len(config.GlobalConfig.ProxyServerNameserverPolicy) > 0 {
		builtinServers = parseSplitDNSNameServers(builtinSplitDNSNameservers)
	}
	bootstrapCandidates := parseSplitDNSNameServers(bootstrapSplitDNSNameservers)
	allCandidates := mergeSplitDNSNameServers(configuredMain, configuredProxy, builtinServers)

	var rawCandidates, domainCandidates []dns.NameServer
	for _, server := range allCandidates {
		if splitDNSNeedsBootstrap(server) {
			domainCandidates = append(domainCandidates, server)
		} else {
			rawCandidates = append(rawCandidates, server)
		}
	}

	totalProbes := len(mergeSplitDNSNameServers(rawCandidates)) + len(mergeSplitDNSNameServers(domainCandidates))
	var probeDone, probeAvail atomic.Int32
	var onProbeDone func(bool)
	if totalProbes > 0 {
		CurrentStepName.Store("探测裂变 DNS")
		ProxyCount.Store(uint32(totalProbes))
		Progress.Store(0)
		Available.Store(0)
		onProbeDone = func(reachable bool) {
			Progress.Store(uint32(probeDone.Add(1)))
			if reachable {
				Available.Store(uint32(probeAvail.Add(1)))
			}
		}
	}

	// 先探测 IP 直连上游，随后再用可用的 IP DNS 引导 DoH / DoT 域名解析。
	rawProbes := probeSplitDNSUpstreamsWithProgress(rawCandidates, nil, onProbeDone)
	bootstrap := filterSplitDNSNameServers(mergeSplitDNSNameServers(rawCandidates, bootstrapCandidates), rawProbes)
	bootstrap = selectSplitDNSProviderServers(bootstrap, rawProbes)
	if len(bootstrap) == 0 {
		bootstrap = parseSplitDNSNameServers([]string{"system"})
	}

	domainProbes := probeSplitDNSUpstreamsWithProgress(domainCandidates, bootstrap, onProbeDone)
	probes := make(map[string]splitDNSProbeResult, len(rawProbes)+len(domainProbes))
	for key, value := range rawProbes {
		probes[key] = value
	}
	for key, value := range domainProbes {
		probes[key] = value
	}

	healthyMain := filterSplitDNSNameServers(configuredMain, probes)
	healthyProxy := filterSplitDNSNameServers(configuredProxy, probes)
	healthyBuiltins := filterSplitDNSNameServers(builtinServers, probes)
	fissionCandidates := mergeSplitDNSNameServers(healthyProxy, healthyMain, healthyBuiltins)
	if len(fissionCandidates) == 0 {
		fissionCandidates = parseSplitDNSNameServers([]string{"system"})
	}

	cfg.Default = bootstrap
	cfg.Main = healthyMain
	if len(cfg.Main) == 0 && len(healthyBuiltins) > 0 {
		cfg.Main, _ = selectSplitDNSFissionServers(healthyBuiltins, nil, probes)
	}

	cfg.ProxyServer = healthyProxy
	if len(cfg.ProxyServer) == 0 && (needFission || len(config.GlobalConfig.ProxyServerNameserverPolicy) > 0) && len(fissionCandidates) > 0 {
		cfg.ProxyServer, _ = selectSplitDNSFissionServers(fissionCandidates, userServers, probes)
	}

	// 保持用户配置的 policy 原样，不把策略 DNS 混入默认轮询池。
	if len(config.GlobalConfig.ProxyServerNameserverPolicy) > 0 {
		for domainStr, value := range config.GlobalConfig.ProxyServerNameserverPolicy {
			var servers []string
			switch values := value.(type) {
			case string:
				servers = []string{values}
			case []interface{}:
				for _, item := range values {
					if item, ok := item.(string); ok {
						servers = append(servers, item)
					}
				}
			case []string:
				servers = values
			}
			parsed := parseSplitDNSNameServers(servers)
			if len(parsed) == 0 {
				continue
			}
			for _, domain := range strings.Split(domainStr, ",") {
				domain = strings.TrimSpace(domain)
				if domain == "" {
					continue
				}
				cfg.ProxyServerPolicy = append(cfg.ProxyServerPolicy, dns.Policy{
					Domain:      domain,
					NameServers: parsed,
				})
			}
		}
	}

	finalResolvers := dns.NewResolver(cfg)
	resolver.DefaultResolver = finalResolvers.Resolver
	resolver.SystemResolver = finalResolvers.Resolver
	if finalResolvers.ProxyResolver != nil && finalResolvers.ProxyResolver.Invalid() {
		resolver.ProxyServerHostResolver = finalResolvers.ProxyResolver
	} else {
		resolver.ProxyServerHostResolver = finalResolvers.Resolver
	}

	if needFission {
		fissionConfig := cfg
		fissionConfig.ProxyServer, _ = selectSplitDNSFissionServers(fissionCandidates, userServers, probes)
		if len(fissionConfig.ProxyServer) == 0 {
			fissionConfig.ProxyServer = fissionCandidates
		}
		fissionResolvers := dns.NewResolver(fissionConfig)
		var fissionFallback resolver.Resolver
		if fissionResolvers.ProxyResolver != nil && fissionResolvers.ProxyResolver.Invalid() {
			fissionFallback = fissionResolvers.ProxyResolver
		} else if fissionResolvers.Resolver != nil && fissionResolvers.Resolver.Invalid() {
			fissionFallback = fissionResolvers.Resolver
		}
		installSplitDNSResolverPool(cfg, fissionFallback, fissionCandidates, userServers, probes)
	}

	Available.Store(0)
	Progress.Store(0)
	ProxyCount.Store(0)
}

func splitDNSFallbackResolver() resolver.Resolver {
	if r := resolver.ProxyServerHostResolver; r != nil && r.Invalid() {
		return r
	}
	if r := resolver.DefaultResolver; r != nil && r.Invalid() {
		return r
	}
	return resolver.SystemResolver
}
