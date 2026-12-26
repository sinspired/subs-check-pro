// Package check 节点裂变逻辑（ProxyIP 域名裂变 & Server 域名裂变）
package check

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/rand"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sinspired/subs-check-pro/v3/config"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

const (
	maxProxyIPFissionIPs        = 8
	maxServerSplitIPs           = 8
	maxSplitDNSConcurrency      = 512
	maxSplitDNSRetryConcurrency = 256
	splitDNSProvidersPerPass    = 2
	splitDNSRetryProviders      = 3
	splitDNSWorkersPerProvider  = 40
	splitDNSLookupTimeout       = 3500 * time.Millisecond
	splitDNSRetryTimeout        = 4500 * time.Millisecond
)

var (
	reProxyIPParam = regexp.MustCompile(`(?i)(?:proxyip|pyip)(?:=|%3d)([^&/?#\s]+)`)
	fakeIPPrefix   = netip.MustParsePrefix("198.18.0.0/15")
)

type proxyIPEntry struct {
	host string
	port string
	sep  string
}

// expandSplitNodes 根据配置执行 ProxyIP 裂变和 Server 域名裂变，保留所有原始节点，
// 将新裂变的节点去重后追加到列表尾部。
func expandSplitNodes(proxies []map[string]any) []map[string]any {
	if len(proxies) == 0 {
		return proxies
	}
	if !config.GlobalConfig.ProxyIPSplit && !config.GlobalConfig.ServerSplit {
		return proxies
	}

	origCount := len(proxies)
	existingKeys := make(map[string]struct{}, origCount*2)
	for _, p := range proxies {
		existingKeys[splitDedupKey(p)] = struct{}{}
	}

	// 先合并收集所有裂变 DNS 任务，再交给同一个高并发池处理。
	// 这样 ProxyIP、Server、CrossSplit 共享 Resolver、并发预算和本轮成功/失败缓存。
	CurrentStepName.Store("裂变 DNS 解析")
	proxyIPHosts, serverHosts := collectSplitDNSHostGroups(proxies, origCount)
	dnsHosts := mergeSplitDNSHostGroups(proxyIPHosts, serverHosts)
	dnsResults := resolveSplitDNSHosts(dnsHosts)
	slog.Debug("裂变 DNS 分类",
		"ProxyIP", len(proxyIPHosts), "ProxyIP成功", countResolvedSplitDNSHosts(proxyIPHosts, dnsResults),
		"Server", len(serverHosts), "Server成功", countResolvedSplitDNSHosts(serverHosts, dnsResults))

	if config.GlobalConfig.ProxyIPSplit {
		CurrentStepName.Store("ProxyIP 裂变")
		var added int
		proxies, added = expandProxyIPNodes(proxies, origCount, existingKeys, dnsResults)
		if added > 0 {
			slog.Info("ProxyIP 裂变新增节点", "新增", added, "总数量", len(proxies))
		}
	}

	if config.GlobalConfig.ServerSplit {
		CurrentStepName.Store("Server 裂变")
		scanCount := origCount
		if config.GlobalConfig.CrossSplit {
			// 开启级联裂变时，同时扫描前面 ProxyIP 裂变出的新节点，做乘积展开。
			scanCount = len(proxies)
		}
		var added int
		proxies, added = expandServerNodes(proxies, scanCount, existingKeys, dnsResults)
		if added > 0 {
			slog.Info("Server 域名裂变新增节点", "新增", added, "总数量", len(proxies))
		}
	}

	return proxies
}

func splitDedupKey(mapping map[string]any) string {
	t, _ := mapping["type"].(string)
	s, _ := mapping["server"].(string)
	p := fmt.Sprint(mapping["port"])
	u, _ := mapping["uuid"].(string)
	if u == "" {
		u, _ = mapping["password"].(string)
	}
	netType, _ := mapping["network"].(string)
	sn, _ := mapping["servername"].(string)
	sni, _ := mapping["sni"].(string)
	_, _, _, val := extractProxyIPOpt(mapping)
	return t + "|" + s + "|" + p + "|" + u + "|" + netType + "|" + sn + "|" + sni + "|" + val
}

func cleanSplitBaseName(mapping map[string]any) string {
	originName := proxyName(mapping)
	subTag, _ := mapping["sub_tag"].(string)
	cleaned := stripTrailingGeneratedTags(originName, subTag, nil)
	if cleaned == "" {
		return originName
	}
	return cleaned
}

func filterAndMergeIPs(addrs []netip.Addr, enableIPv6 bool, limit int) []string {
	seen := make(map[string]struct{}, len(addrs))
	var v4List, v6List []string
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() ||
			addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsMulticast() || addr.IsUnspecified() || fakeIPPrefix.Contains(addr) {
			continue
		}
		if addr.Is6() && !enableIPv6 {
			continue
		}
		s := addr.String()
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		if addr.Is6() {
			v6List = append(v6List, s)
		} else {
			v4List = append(v4List, s)
		}
	}

	merged := make([]string, 0, min(len(v4List)+len(v6List), limit))
	for i := 0; len(merged) < limit && (i < len(v4List) || i < len(v6List)); i++ {
		if i < len(v4List) && len(merged) < limit {
			merged = append(merged, v4List[i])
		}
		if i < len(v6List) && len(merged) < limit {
			merged = append(merged, v6List[i])
		}
	}
	return merged
}

// ==================== 1. ProxyIP 域名裂变（兼容 IPv4 / IPv6） ====================

func extractProxyIPOpt(mapping map[string]any) (optKey, fieldKey string, opts map[string]any, origVal string) {
	if mapping == nil {
		return "", "", nil, ""
	}
	candidates := []struct {
		opt   string
		field string
	}{
		{"xhttp-opts", "path"},
		{"ws-opts", "path"},
		{"h2-opts", "path"},
		{"grpc-opts", "grpc-service-name"},
	}
	for _, c := range candidates {
		if m, ok := mapping[c.opt].(map[string]any); ok {
			if v, ok := m[c.field].(string); ok && v != "" && reProxyIPParam.MatchString(v) {
				return c.opt, c.field, m, v
			}
		}
	}
	return "", "", nil, ""
}

func parseProxyIPEntries(rawVal string) []proxyIPEntry {
	replacer := strings.NewReplacer(
		"%2C", ",", "%2c", ",",
		"%5B", "[", "%5b", "[",
		"%5D", "]", "%5d", "]",
	)
	normalized := replacer.Replace(rawVal)
	parts := strings.Split(normalized, ",")
	entries := make([]proxyIPEntry, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		sep := ":"
		candidate := part
		lowerPart := strings.ToLower(part)
		if idx := strings.Index(lowerPart, "%3a"); idx >= 0 {
			sep = part[idx : idx+3]
			candidate = part[:idx] + ":" + part[idx+3:]
		}
		host := candidate
		port := ""
		if h, p, err := net.SplitHostPort(candidate); err == nil {
			host = h
			port = p
		}
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
		if host == "" || net.ParseIP(host) != nil {
			continue // 已经是 IP（含 IPv4 / IPv6），不裂变
		}
		entries = append(entries, proxyIPEntry{
			host: host,
			port: port,
			sep:  sep,
		})
	}
	return entries
}

// normalizeSplitHost 统一 DNS 缓存键，避免大小写和末尾点造成重复查询。
func normalizeSplitHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.Trim(host, "[]")
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

// collectSplitDNSHostGroups 一次收集 ProxyIP、Server 和级联裂变涉及的所有域名。
// ProxyIP 裂变生成的节点会继承原节点 server，因此原始节点中的 server 域名已覆盖级联所需查询。
func collectSplitDNSHostGroups(proxies []map[string]any, scanCount int) (proxyIPHosts, serverHosts []string) {
	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	if scanCount <= 0 {
		return nil, nil
	}
	proxySeen := make(map[string]struct{}, scanCount)
	serverSeen := make(map[string]struct{}, scanCount)
	addHost := func(target *[]string, seen map[string]struct{}, host string) {
		host = normalizeSplitHost(host)
		if host == "" || net.ParseIP(host) != nil {
			return
		}
		if _, ok := seen[host]; ok {
			return
		}
		seen[host] = struct{}{}
		*target = append(*target, host)
	}

	for _, mapping := range proxies[:scanCount] {
		if config.GlobalConfig.ProxyIPSplit {
			_, _, _, origVal := extractProxyIPOpt(mapping)
			if origVal != "" {
				if match := reProxyIPParam.FindStringSubmatch(origVal); len(match) == 2 {
					for _, entry := range parseProxyIPEntries(match[1]) {
						addHost(&proxyIPHosts, proxySeen, entry.host)
					}
				}
			}
		}
		if config.GlobalConfig.ServerSplit {
			server, _ := mapping["server"].(string)
			server = strings.TrimSpace(strings.Trim(server, "[]"))
			if !strings.EqualFold(server, "localhost") {
				addHost(&serverHosts, serverSeen, server)
			}
		}
	}
	return proxyIPHosts, serverHosts
}

func mergeSplitDNSHostGroups(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var hosts []string
	for _, group := range groups {
		for _, host := range group {
			if _, exists := seen[host]; exists {
				continue
			}
			seen[host] = struct{}{}
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func countResolvedSplitDNSHosts(hosts []string, results map[string][]string) int {
	count := 0
	for _, host := range hosts {
		if len(results[normalizeSplitHost(host)]) > 0 {
			count++
		}
	}
	return count
}

// collectSplitDNSHosts 保留统一收集入口，ProxyIP、Server 和 CrossSplit 共用去重结果。
func collectSplitDNSHosts(proxies []map[string]any, scanCount int) []string {
	proxyIPHosts, serverHosts := collectSplitDNSHostGroups(proxies, scanCount)
	return mergeSplitDNSHostGroups(proxyIPHosts, serverHosts)
}

// splitDNSWorkerBudgets 按健康提供商数量控制并发：既吃满异步 IO，又不至于引发路由器/公共 DNS UDP 丢包限流。
func splitDNSWorkerBudgets(providers int) (first, retry int) {
	if providers <= 0 {
		return 128, 64
	}
	first = min(maxSplitDNSConcurrency, max(128, providers*splitDNSWorkersPerProvider))
	retry = min(maxSplitDNSRetryConcurrency, max(64, first/2))
	return first, retry
}

// resolveSplitDNSHosts 使用统一 DNS Worker Pool 解析所有裂变域名。
// 普通域名每轮并行查询多个健康提供商；失败项第二轮更换未尝试的上游并补充。
// 命中 proxy-server-nameserver-policy 的域名始终交给 Mihomo 原生 Resolver。
func resolveSplitDNSHosts(hosts []string) map[string][]string {
	if len(hosts) == 0 {
		return make(map[string][]string)
	}
	fallbackResolver := splitDNSFallbackResolver()
	if fallbackResolver == nil || !fallbackResolver.Invalid() {
		slog.Warn("Mihomo DNS Resolver 尚未初始化，跳过域名裂变解析")
		return make(map[string][]string)
	}

	defer func() {
		Available.Store(0)
		Progress.Store(0)
		ProxyCount.Store(0)
		activeSplitDNSPool.Store(nil)
	}()

	started := time.Now()
	providers, _, _ := splitDNSPoolStats()
	firstWorkers, retryWorkers := splitDNSWorkerBudgets(providers)

	onProgress := func(stepName string, done, total, available int) {
		CurrentStepName.Store(stepName)
		ProxyCount.Store(uint32(total))
		Progress.Store(uint32(done))
		Available.Store(uint32(available))
	}

	resolved, stats := resolveSplitDNSHostsWithRetryProgress(
		hosts,
		firstWorkers,
		retryWorkers,
		config.GlobalConfig.EnableIPv6,
		lookupSplitDNSHost,
		lookupSplitDNSHostRetry,
		nil,
		onProgress,
	)

	lanes, fallbacks, cooldownSkips := splitDNSPoolStats()
	slog.Info("裂变 DNS 完成",
		"域名", stats.total,
		"首轮", stats.firstSuccess,
		"补充", stats.retrySuccess,
		"成功", stats.firstSuccess+stats.retrySuccess,
		"失败", stats.finalFailures,
		"上游", lanes,
		"并发", stats.firstWorkers,
		"耗时", time.Since(started).Round(time.Millisecond))
	slog.Debug("裂变 DNS 调度", "待补充", stats.retryCandidates,
		"完整Resolver", fallbacks, "熔断跳过", cooldownSkips,
		"补充并发", stats.retryWorkers)
	return resolved
}

type splitDNSBatchResult struct {
	addrs []netip.Addr
	err   error
}

type splitDNSResolveStats struct {
	total           int
	firstSuccess    int
	retryCandidates int
	retrySuccess    int
	finalFailures   int
	firstWorkers    int
	retryWorkers    int
}

type splitDNSProgressFunc func(stepName string, done, total, available int)

func uniqueSplitDNSHosts(hosts []string) []string {
	uniqueHosts := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		host = normalizeSplitHost(host)
		if host == "" {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		uniqueHosts = append(uniqueHosts, host)
	}
	return uniqueHosts
}

func runSplitDNSBatch(
	hosts []string,
	maxWorkers int,
	timeout time.Duration,
	lookup func(context.Context, string) ([]netip.Addr, error),
) (map[string]splitDNSBatchResult, int) {
	return runSplitDNSBatchWithProgress(hosts, maxWorkers, timeout, false, lookup, nil, "")
}

func runSplitDNSBatchWithProgress(
	hosts []string,
	maxWorkers int,
	timeout time.Duration,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
	onProgress splitDNSProgressFunc,
	stepName string,
) (map[string]splitDNSBatchResult, int) {
	results := make(map[string]splitDNSBatchResult, len(hosts))
	total := len(hosts)
	if total == 0 {
		return results, 0
	}
	if onProgress != nil {
		onProgress(stepName, 0, total, 0)
	}

	workers := min(total, max(1, maxWorkers))
	jobs := make(chan string, total)
	for _, host := range hosts {
		jobs <- host
	}
	close(jobs)

	var (
		mu        sync.Mutex
		wg        sync.WaitGroup
		doneCount atomic.Int32
		availCnt  atomic.Int32
	)
	ipLimit := max(maxProxyIPFissionIPs, maxServerSplitIPs)
	for range workers {
		wg.Go(func() {
			for host := range jobs {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				var addrs []netip.Addr
				var err error
				if lookup == nil {
					err = fmt.Errorf("DNS lookup function is nil")
				} else {
					addrs, err = lookup(ctx, host)
				}
				cancel()

				mu.Lock()
				results[host] = splitDNSBatchResult{addrs: addrs, err: err}
				mu.Unlock()

				if onProgress != nil {
					done := int(doneCount.Add(1))
					var avail int
					if len(filterAndMergeIPs(addrs, enableIPv6, ipLimit)) > 0 {
						avail = int(availCnt.Add(1))
					} else {
						avail = int(availCnt.Load())
					}
					onProgress(stepName, done, total, avail)
				}
			}
		})
	}
	wg.Wait()
	return results, workers
}

// randomizeSplitDNSHostOrder 每轮随机打乱域名顺序。
// 后续由各 DNS 策略组独立的原子轮询游标均衡分配上游，兼顾随机映射与负载均衡。
func randomizeSplitDNSHostOrder(hosts []string) {
	if len(hosts) > 1 {
		rand.Shuffle(len(hosts), func(i, j int) {
			hosts[i], hosts[j] = hosts[j], hosts[i]
		})
	}
}

func resolveSplitDNSHostsWithRetry(
	hosts []string,
	maxWorkers int,
	retryWorkers int,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
	retryLookup func(context.Context, string) ([]netip.Addr, error),
	prepareRetry func(),
) (map[string][]string, splitDNSResolveStats) {
	return resolveSplitDNSHostsWithRetryProgress(
		hosts, maxWorkers, retryWorkers, enableIPv6, lookup, retryLookup, prepareRetry, nil,
	)
}

// resolveSplitDNSHostsWithRetryProgress 分成两轮：首轮并行查两家（含至少一家优先通道），
// 第二轮只处理首轮没有可用 IP 的域名，并选择尚未尝试的其他上游。
func resolveSplitDNSHostsWithRetryProgress(
	hosts []string,
	maxWorkers int,
	retryWorkers int,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
	retryLookup func(context.Context, string) ([]netip.Addr, error),
	prepareRetry func(),
	onProgress splitDNSProgressFunc,
) (map[string][]string, splitDNSResolveStats) {
	uniqueHosts := uniqueSplitDNSHosts(hosts)
	randomizeSplitDNSHostOrder(uniqueHosts)
	resolved := make(map[string][]string, len(uniqueHosts))
	stats := splitDNSResolveStats{total: len(uniqueHosts)}
	if len(uniqueHosts) == 0 {
		return resolved, stats
	}

	ipLimit := max(maxProxyIPFissionIPs, maxServerSplitIPs)
	firstResults, firstWorkers := runSplitDNSBatchWithProgress(
		uniqueHosts, maxWorkers, splitDNSLookupTimeout, enableIPv6, lookup, onProgress, "裂变 DNS 解析",
	)
	stats.firstWorkers = firstWorkers
	retryHosts := make([]string, 0, len(uniqueHosts)/2)
	for _, host := range uniqueHosts {
		result := firstResults[host]
		ips := filterAndMergeIPs(result.addrs, enableIPv6, ipLimit)
		if len(ips) > 0 {
			resolved[host] = ips
			stats.firstSuccess++
			continue
		}
		resolved[host] = nil
		// 以过滤后的可用 IP 为准：即使 DNS 返回了 AAAA、私网、FakeIP 或其他
		// 被过滤地址，也应让另一组 DNS 有机会返回可用 IP。
		if result.err == nil || isSplitDNSRetryable(result.err) {
			retryHosts = append(retryHosts, host)
		}
	}

	stats.retryCandidates = len(retryHosts)
	if len(retryHosts) > 0 {
		randomizeSplitDNSHostOrder(retryHosts)
		if prepareRetry != nil {
			prepareRetry()
		}
		if retryLookup == nil {
			retryLookup = lookup
		}
		secondResults, retryWorkerCount := runSplitDNSBatchWithProgress(
			retryHosts, retryWorkers, splitDNSRetryTimeout, enableIPv6, retryLookup, onProgress, "裂变 DNS 补充",
		)
		stats.retryWorkers = retryWorkerCount
		for _, host := range retryHosts {
			result := secondResults[host]
			ips := filterAndMergeIPs(result.addrs, enableIPv6, ipLimit)
			if len(ips) > 0 {
				resolved[host] = ips
				stats.retrySuccess++
			}
		}
	}
	stats.finalFailures = stats.total - stats.firstSuccess - stats.retrySuccess
	return resolved, stats
}

// resolveSplitDNSHostsWith 是单轮共享 DNS Worker Pool 的测试辅助实现。
// 输入域名会先规范化、去重；同一轮内每个域名只查询一次。
func resolveSplitDNSHostsWith(
	hosts []string,
	maxWorkers int,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
) (map[string][]string, int, int) {
	uniqueHosts := uniqueSplitDNSHosts(hosts)
	resolved := make(map[string][]string, len(uniqueHosts))
	if len(uniqueHosts) == 0 {
		return resolved, 0, 0
	}
	results, workers := runSplitDNSBatch(uniqueHosts, maxWorkers, splitDNSLookupTimeout, lookup)
	success := 0
	for _, host := range uniqueHosts {
		ips := filterAndMergeIPs(results[host].addrs, enableIPv6, max(maxProxyIPFissionIPs, maxServerSplitIPs))
		resolved[host] = ips
		if len(ips) > 0 {
			success++
		}
	}
	return resolved, success, workers
}

func formatProxyIPTarget(ip string, entry proxyIPEntry) string {
	hostStr := ip
	if addr, err := netip.ParseAddr(ip); err == nil && addr.Is6() {
		// URL/path 中的 IPv6 需用方括号包裹，兼容后续拼接端口及 Worker 解析
		hostStr = "[" + ip + "]"
	}
	if entry.port != "" {
		return hostStr + entry.sep + entry.port
	}
	return hostStr
}

func expandProxyIPNodes(proxies []map[string]any, scanCount int, existingKeys map[string]struct{}, dnsResults map[string][]string) ([]map[string]any, int) {
	type fissionCandidate struct {
		mapping  map[string]any
		optKey   string
		fieldKey string
		opts     map[string]any
		origVal  string
		rawParam string
		entries  []proxyIPEntry
	}

	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	var candidates []fissionCandidate
	for _, p := range proxies[:scanCount] {
		optKey, fieldKey, opts, origVal := extractProxyIPOpt(p)
		if optKey == "" {
			continue
		}
		m := reProxyIPParam.FindStringSubmatch(origVal)
		if len(m) != 2 {
			continue
		}
		entries := parseProxyIPEntries(m[1])
		if len(entries) == 0 {
			continue
		}
		candidates = append(candidates, fissionCandidate{
			mapping:  p,
			optKey:   optKey,
			fieldKey: fieldKey,
			opts:     opts,
			origVal:  origVal,
			rawParam: m[1],
			entries:  entries,
		})
	}

	if len(candidates) == 0 {
		return proxies, 0
	}

	extra := make([]map[string]any, 0, len(candidates)*2)
	for _, c := range candidates {
		subURL, _ := c.mapping["sub_url"].(string)
		fromLocalHistory := proxyutils.IsLocalHistorySource(subURL)
		baseName := cleanSplitBaseName(c.mapping)

		spawned := 0
		for _, entry := range c.entries {
			if spawned >= maxProxyIPFissionIPs {
				break
			}
			ips := dnsResults[normalizeSplitHost(entry.host)]
			for _, ip := range ips {
				if spawned >= maxProxyIPFissionIPs {
					break
				}
				newTarget := formatProxyIPTarget(ip, entry)
				newVal := strings.Replace(c.origVal, c.rawParam, newTarget, 1)

				cloned := maps.Clone(c.mapping)
				delete(cloned, "history_score")
				if fromLocalHistory {
					delete(cloned, "sub_url")
					delete(cloned, "sub_tag")
				}
				newOpts := maps.Clone(c.opts)
				newOpts[c.fieldKey] = newVal
				cloned[c.optKey] = newOpts
				cloned["name"] = fmt.Sprintf("%s#%s", baseName, ip)

				key := splitDedupKey(cloned)
				if _, exists := existingKeys[key]; !exists {
					existingKeys[key] = struct{}{}
					extra = append(extra, cloned)
					spawned++
				}
			}
		}
	}

	if len(extra) == 0 {
		return proxies, 0
	}
	return append(proxies, extra...), len(extra)
}

// ==================== 2. Server 域名裂变（兼容 IPv4 / IPv6） ====================

func preserveDomainMetadataOnServerSplit(cloned map[string]any, origServer string) {
	proxyType, _ := cloned["type"].(string)
	proxyType = strings.ToLower(strings.TrimSpace(proxyType))

	// 1. 保留 TLS SNI（vless/vmess 认 servername；trojan/hy2/tuic/anytls 等认 sni）
	switch proxyType {
	case "vless", "vmess":
		if sn, _ := cloned["servername"].(string); strings.TrimSpace(sn) == "" {
			tlsOn, _ := cloned["tls"].(bool)
			_, hasReality := cloned["reality-opts"]
			if tlsOn || hasReality {
				cloned["servername"] = origServer
			}
		}
	case "trojan", "hysteria", "hysteria2", "tuic", "anytls", "mieru", "shadowquic":
		if sni, _ := cloned["sni"].(string); strings.TrimSpace(sni) == "" {
			cloned["sni"] = origServer
		}
	case "http", "socks5":
		if tlsOn, _ := cloned["tls"].(bool); tlsOn {
			if sni, _ := cloned["sni"].(string); strings.TrimSpace(sni) == "" {
				cloned["sni"] = origServer
			}
		}
	}

	// 2. 保留传输层 Host（若未单独设置）
	if opts, ok := cloned["xhttp-opts"].(map[string]any); ok {
		if h, _ := opts["host"].(string); strings.TrimSpace(h) == "" {
			newOpts := maps.Clone(opts)
			newOpts["host"] = origServer
			cloned["xhttp-opts"] = newOpts
		}
	}
	if opts, ok := cloned["ws-opts"].(map[string]any); ok {
		sn, _ := cloned["servername"].(string)
		sni, _ := cloned["sni"].(string)
		if headers, ok := opts["headers"].(map[string]any); ok {
			_, hasUpper := headers["Host"]
			_, hasLower := headers["host"]
			if !hasUpper && !hasLower && strings.TrimSpace(sn) == "" && strings.TrimSpace(sni) == "" {
				newHeaders := maps.Clone(headers)
				newHeaders["Host"] = origServer
				newOpts := maps.Clone(opts)
				newOpts["headers"] = newHeaders
				cloned["ws-opts"] = newOpts
			}
		} else if strings.TrimSpace(sn) == "" && strings.TrimSpace(sni) == "" {
			newOpts := maps.Clone(opts)
			newOpts["headers"] = map[string]any{"Host": origServer}
			cloned["ws-opts"] = newOpts
		}
	}
	if opts, ok := cloned["h2-opts"].(map[string]any); ok {
		if _, hasHost := opts["host"]; !hasHost {
			newOpts := maps.Clone(opts)
			newOpts["host"] = []string{origServer}
			cloned["h2-opts"] = newOpts
		}
	}
}

func expandServerNodes(proxies []map[string]any, scanCount int, existingKeys map[string]struct{}, dnsResults map[string][]string) ([]map[string]any, int) {
	type serverCandidate struct {
		mapping map[string]any
		server  string
	}

	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	var candidates []serverCandidate
	for _, p := range proxies[:scanCount] {
		srv, _ := p["server"].(string)
		srv = strings.TrimSpace(srv)
		trimmed := strings.TrimPrefix(strings.TrimSuffix(srv, "]"), "[")
		if srv == "" || strings.EqualFold(srv, "localhost") || net.ParseIP(trimmed) != nil {
			continue
		}
		candidates = append(candidates, serverCandidate{
			mapping: p,
			server:  srv,
		})
	}

	if len(candidates) == 0 {
		return proxies, 0
	}

	extra := make([]map[string]any, 0, len(candidates)*2)
	for _, c := range candidates {
		ips := dnsResults[normalizeSplitHost(c.server)]
		if len(ips) == 0 {
			continue
		}

		subURL, _ := c.mapping["sub_url"].(string)
		fromLocalHistory := proxyutils.IsLocalHistorySource(subURL)
		baseName := cleanSplitBaseName(c.mapping)

		for _, ip := range ips {
			cloned := maps.Clone(c.mapping)
			delete(cloned, "history_score")
			if fromLocalHistory {
				delete(cloned, "sub_url")
				delete(cloned, "sub_tag")
			}
			preserveDomainMetadataOnServerSplit(cloned, c.server)
			// mihomo 的 server 字段对 IPv6 不带中括号。
			cloned["server"] = ip
			cloned["name"] = fmt.Sprintf("%s#%s", baseName, ip)

			key := splitDedupKey(cloned)
			if _, exists := existingKeys[key]; !exists {
				existingKeys[key] = struct{}{}
				extra = append(extra, cloned)
			}
		}
	}

	if len(extra) == 0 {
		return proxies, 0
	}
	return append(proxies, extra...), len(extra)
}
