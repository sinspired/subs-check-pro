// Package check 节点裂变逻辑（ProxyIP 域名裂变 & Server 域名裂变）
package check

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"maps"
	"math/rand"
	"net"
	"net/netip"
	"regexp"
	"runtime/debug"
	"strconv"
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
	maxSplitDNSRetryConcurrency = 384
	splitDNSProvidersPerPass    = 2
	splitDNSRetryProviders      = 3
	splitDNSWorkersPerProvider  = 40
	splitDNSLookupTimeout       = 3500 * time.Millisecond
	splitDNSRetryTimeout        = 2 * time.Second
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

// setSplitDNSProgress 在切换阶段时先写入计数，再发布阶段名，避免 UI 读到新阶段名和旧阶段的 100%。
func setSplitDNSProgress(stepName string, done, total, available int) {
	if total < 0 {
		total = 0
	}
	if done < 0 {
		done = 0
	}
	if available < 0 {
		available = 0
	}
	ProxyCount.Store(uint32(total))
	Progress.Store(uint32(done))
	Available.Store(uint32(available))
	CurrentStepName.Store(stepName)
}

// storeSplitDNSProgressMax 防止并发 Worker 的回调乱序，导致进度数值倒退。
func storeSplitDNSProgressMax(target *atomic.Uint32, value uint32) {
	for {
		current := target.Load()
		if value <= current || target.CompareAndSwap(current, value) {
			return
		}
	}
}

// splitDNSProgressReporter 只在同一阶段内保证进度单调；切换阶段时重新初始化计数。
// 首轮与补充轮的总数不同，不能把首轮的 100% 带入补充轮。
type splitDNSProgressReporter struct {
	mu       sync.Mutex
	stepName string
}

func (r *splitDNSProgressReporter) report(stepName string, done, total, available int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stepName != stepName {
		r.stepName = stepName
		setSplitDNSProgress(stepName, done, total, available)
		return
	}
	if total < 0 {
		total = 0
	}
	if available < 0 {
		available = 0
	}
	ProxyCount.Store(uint32(total))
	storeSplitDNSProgressMax(&Progress, uint32(max(0, done)))
	storeSplitDNSProgressMax(&Available, uint32(available))
	CurrentStepName.Store(stepName)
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

	// 域名收集、整理、实际解析分开显示，不能沿用 DNS 上游预探测阶段的 100% 进度。
	setSplitDNSProgress("收集裂变域名", 0, origCount, 0)
	proxyIPHosts, serverHosts := collectSplitDNSHostGroups(proxies, origCount)

	// 两组域名先合并，再由解析入口统一规范化去重；避免建立两份大规模去重索引。
	rawHostCount := len(proxyIPHosts) + len(serverHosts)
	setSplitDNSProgress("整理裂变域名", 0, rawHostCount, 0)
	dnsHosts := make([]string, 0, rawHostCount)
	dnsHosts = append(dnsHosts, proxyIPHosts...)
	dnsHosts = append(dnsHosts, serverHosts...)
	dnsResults := resolveSplitDNSHosts(dnsHosts)
	slog.Debug("裂变 DNS 分类",
		"ProxyIP", len(proxyIPHosts), "ProxyIP成功", countResolvedSplitDNSHosts(proxyIPHosts, dnsResults),
		"Server", len(serverHosts), "Server成功", countResolvedSplitDNSHosts(serverHosts, dnsResults))

	// 解析结束后不再需要分类域名切片，尽早断开对字符串数组的引用。
	dnsHosts = nil
	proxyIPHosts = nil
	serverHosts = nil

	// DNS Worker、首轮/补充轮结果切片和任务队列都已随解析函数返回而失去引用。
	// 在创建百万级节点去重索引前主动回收，避免 DNS 阶段的临时堆对象与裂变索引叠加。
	// dnsResults 仍然保留，因为后续 ProxyIP / Server 裂变还需要使用它。
	if origCount >= largeNodeThreshold {
		setSplitDNSProgress("整理 DNS 临时内存", 0, 0, 0)
		debug.FreeOSMemory()
		logLargeNodeMemory("DNS 解析后回收临时内存", origCount)
	}

	// DNS 阶段可能持续较长时间。百万节点的去重索引不应在这段时间常驻内存；
	// 只有确实解析到可用 IP 时，才在裂变前构建一次，并由两种裂变共享。
	var hasResolvedIP bool
	for _, ips := range dnsResults {
		if len(ips) > 0 {
			hasResolvedIP = true
			break
		}
	}
	var deduper *splitNodeDeduper
	dedupStarted := time.Now()
	if hasResolvedIP {
		if origCount >= largeNodeThreshold {
			setSplitDNSProgress("构建裂变去重索引", 0, origCount, 0)
		}
		deduper = newSplitNodeDeduper(origCount)
		for index, p := range proxies {
			deduper.Add(p)
			if origCount >= largeNodeThreshold && (index%4096 == 4095 || index+1 == origCount) {
				storeSplitDNSProgressMax(&Progress, uint32(index+1))
			}
		}
	}
	if deduper == nil {
		return proxies
	}
	if origCount >= largeNodeThreshold {
		slog.Debug("裂变去重索引完成", "节点", origCount, "耗时", time.Since(dedupStarted).Round(time.Millisecond))
		logLargeNodeMemory("裂变去重索引后", origCount)
	}

	if config.GlobalConfig.ProxyIPSplit {
		setSplitDNSProgress("ProxyIP 裂变", 0, 0, 0)
		phaseStarted := time.Now()
		var added int
		proxies, added = expandProxyIPNodes(proxies, origCount, deduper, dnsResults)
		if added > 0 {
			slog.Info("ProxyIP 裂变新增节点", "新增", added, "总数量", len(proxies))
		}
		if origCount >= largeNodeThreshold {
			slog.Debug("ProxyIP 域名裂变处理完成", "扫描节点", origCount, "新增", added, "耗时", time.Since(phaseStarted).Round(time.Millisecond))
			logLargeNodeMemory("ProxyIP 裂变后", len(proxies))
		}
	}

	if config.GlobalConfig.ServerSplit {
		setSplitDNSProgress("Server 裂变", 0, 0, 0)
		scanCount := origCount
		if config.GlobalConfig.CrossSplit {
			// 开启级联裂变时，同时扫描前面 ProxyIP 裂变出的新节点，做乘积展开。
			scanCount = len(proxies)
		}
		phaseStarted := time.Now()
		var added int
		proxies, added = expandServerNodes(proxies, scanCount, deduper, dnsResults)
		if added > 0 {
			slog.Info("Server 域名裂变新增节点", "新增", added, "总数量", len(proxies))
		}
		if origCount >= largeNodeThreshold {
			slog.Debug("Server 域名裂变处理完成", "扫描节点", scanCount, "新增", added, "耗时", time.Since(phaseStarted).Round(time.Millisecond))
			logLargeNodeMemory("Server 裂变后", len(proxies))
		}
	}

	return proxies
}

type splitDedupFields struct {
	typ, server, port, credential string
	network, servername, sni      string
	proxyIP                       string
}

func splitDedupPort(value any) string {
	switch port := value.(type) {
	case string:
		return port
	case int:
		return strconv.Itoa(port)
	case int8:
		return strconv.FormatInt(int64(port), 10)
	case int16:
		return strconv.FormatInt(int64(port), 10)
	case int32:
		return strconv.FormatInt(int64(port), 10)
	case int64:
		return strconv.FormatInt(port, 10)
	case uint:
		return strconv.FormatUint(uint64(port), 10)
	case uint8:
		return strconv.FormatUint(uint64(port), 10)
	case uint16:
		return strconv.FormatUint(uint64(port), 10)
	case uint32:
		return strconv.FormatUint(uint64(port), 10)
	case uint64:
		return strconv.FormatUint(port, 10)
	case float32:
		return strconv.FormatFloat(float64(port), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(port, 'f', -1, 64)
	default:
		return fmt.Sprint(value)
	}
}

func splitDedupParts(mapping map[string]any) splitDedupFields {
	t, _ := mapping["type"].(string)
	s, _ := mapping["server"].(string)
	u, _ := mapping["uuid"].(string)
	if u == "" {
		u, _ = mapping["password"].(string)
	}
	netType, _ := mapping["network"].(string)
	sn, _ := mapping["servername"].(string)
	sni, _ := mapping["sni"].(string)
	_, _, _, proxyIP := extractProxyIPOpt(mapping)
	return splitDedupFields{
		typ: t, server: s, port: splitDedupPort(mapping["port"]), credential: u,
		network: netType, servername: sn, sni: sni, proxyIP: proxyIP,
	}
}

func splitDedupKey(mapping map[string]any) string {
	f := splitDedupParts(mapping)
	return f.typ + "|" + f.server + "|" + f.port + "|" + f.credential + "|" +
		f.network + "|" + f.servername + "|" + f.sni + "|" + f.proxyIP
}

// splitNodeDeduper 使用 64 位指纹建立紧凑索引。指纹冲突时再比较原始字段，
// 因此不会因为哈希碰撞误删节点；正常情况下无需为每个节点额外分配长字符串键。
type splitNodeDeduper struct {
	seed       maphash.Seed
	primary    map[uint64]map[string]any
	collisions map[uint64][]map[string]any
}

func newSplitNodeDeduper(capacity int) *splitNodeDeduper {
	if capacity < 0 {
		capacity = 0
	}
	return &splitNodeDeduper{
		seed:    maphash.MakeSeed(),
		primary: make(map[uint64]map[string]any, capacity),
	}
}

func (d *splitNodeDeduper) fingerprint(mapping map[string]any) uint64 {
	f := splitDedupParts(mapping)
	var h maphash.Hash
	h.SetSeed(d.seed)
	for _, value := range [...]string{
		f.typ, f.server, f.port, f.credential,
		f.network, f.servername, f.sni, f.proxyIP,
	} {
		h.WriteString(value)
		h.WriteByte(0xff)
	}
	return h.Sum64()
}

func splitDedupEqual(a, b map[string]any) bool {
	return splitDedupParts(a) == splitDedupParts(b)
}

// Add 返回 true 表示该节点此前未出现，false 表示存在完全相同的节点。
func (d *splitNodeDeduper) Add(mapping map[string]any) bool {
	fingerprint := d.fingerprint(mapping)
	if previous, exists := d.primary[fingerprint]; !exists {
		d.primary[fingerprint] = mapping
		return true
	} else if splitDedupEqual(previous, mapping) {
		return false
	}

	for _, previous := range d.collisions[fingerprint] {
		if splitDedupEqual(previous, mapping) {
			return false
		}
	}
	if d.collisions == nil {
		d.collisions = make(map[uint64][]map[string]any)
	}
	d.collisions[fingerprint] = append(d.collisions[fingerprint], mapping)
	return true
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
	// 该函数也参与百万节点去重指纹计算，直接检查固定字段，避免每次调用
	// 都构造候选切片。
	if m, ok := mapping["xhttp-opts"].(map[string]any); ok {
		if v, ok := m["path"].(string); ok && v != "" && reProxyIPParam.MatchString(v) {
			return "xhttp-opts", "path", m, v
		}
	}
	if m, ok := mapping["ws-opts"].(map[string]any); ok {
		if v, ok := m["path"].(string); ok && v != "" && reProxyIPParam.MatchString(v) {
			return "ws-opts", "path", m, v
		}
	}
	if m, ok := mapping["h2-opts"].(map[string]any); ok {
		if v, ok := m["path"].(string); ok && v != "" && reProxyIPParam.MatchString(v) {
			return "h2-opts", "path", m, v
		}
	}
	if m, ok := mapping["grpc-opts"].(map[string]any); ok {
		if v, ok := m["grpc-service-name"].(string); ok && v != "" && reProxyIPParam.MatchString(v) {
			return "grpc-opts", "grpc-service-name", m, v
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
	// 唯一域名通常只占节点总量的一小部分。按节点数全量预留会在百万节点时
	// 为两个 map 白白分配百万级桶；使用较小初始容量，必要时再自然扩容。
	seenHint := min(scanCount, min(65536, max(64, scanCount/16)))
	var proxySeen, serverSeen map[string]struct{}
	if config.GlobalConfig.ProxyIPSplit {
		proxySeen = make(map[string]struct{}, seenHint)
	}
	if config.GlobalConfig.ServerSplit {
		serverSeen = make(map[string]struct{}, seenHint)
	}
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

	for index, mapping := range proxies[:scanCount] {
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
		if index%4096 == 4095 || index+1 == scanCount {
			storeSplitDNSProgressMax(&Progress, uint32(index+1))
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

// splitDNSWorkerBudgets 按健康提供商数量控制并发：既吃满异步 IO，又不至于引发路由器/公共 DNS UDP 丢包限流。
func splitDNSWorkerBudgets(providers int) (first, retry int) {
	if providers <= 0 {
		return 128, 64
	}
	first = min(maxSplitDNSConcurrency, max(128, providers*splitDNSWorkersPerProvider))
	// 补充轮每个域名最多并发查询 3 家未尝试上游，按首轮的 75% 分配 Worker，
	// 让每家上游的平均并发压力接近首轮，同时受每上游并发槽位限制。
	retry = min(maxSplitDNSRetryConcurrency, max(96, first*3/4))
	return first, retry
}

// resolveSplitDNSHosts 使用统一 DNS Worker Pool 解析所有裂变域名。
// 普通域名每轮并行查询多个健康提供商；失败项第二轮更换未尝试的上游并补充。
// 命中 proxy-server-nameserver-policy 的域名始终交给 Mihomo 原生 Resolver。
func resolveSplitDNSHosts(hosts []string) map[string][]string {
	uniqueHosts := uniqueSplitDNSHostsWithProgress(hosts, func(done, total int) {
		ProxyCount.Store(uint32(total))
		storeSplitDNSProgressMax(&Progress, uint32(done))
	})
	setSplitDNSProgress("裂变 DNS 解析", 0, 0, 0)
	return resolveUniqueSplitDNSHosts(uniqueHosts)
}

func resolveUniqueSplitDNSHosts(uniqueHosts []string) map[string][]string {
	if len(uniqueHosts) == 0 {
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

	progressReporter := &splitDNSProgressReporter{}
	onProgress := progressReporter.report

	resolved, stats := resolveUniqueSplitDNSHostsWithRetryProgress(
		uniqueHosts,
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
		"确定无记录", stats.definitiveMisses,
		"补充", stats.retrySuccess,
		"待补充", stats.retryCandidates,
		"成功", stats.firstSuccess+stats.retrySuccess,
		"失败", stats.finalFailures,
		"上游", lanes,
		"并发", stats.firstWorkers,
		"首轮耗时", stats.firstDuration.Round(time.Millisecond),
		"补充耗时", stats.retryDuration.Round(time.Millisecond),
		"耗时", time.Since(started).Round(time.Millisecond))
	slog.Debug("裂变 DNS 调度", "待补充", stats.retryCandidates,
		"完整Resolver", fallbacks, "熔断跳过", cooldownSkips,
		"补充并发", stats.retryWorkers,
		"首轮超时", stats.firstTimeouts,
		"补充超时", stats.retryTimeouts)
	return resolved
}

type splitDNSBatchResult struct {
	ips []string
	err error
}

type splitDNSResolveStats struct {
	total            int
	firstSuccess     int
	definitiveMisses int
	firstTimeouts    int
	retryCandidates  int
	retrySuccess     int
	retryTimeouts    int
	finalFailures    int
	firstWorkers     int
	retryWorkers     int
	firstDuration    time.Duration
	retryDuration    time.Duration
}

type splitDNSProgressFunc func(stepName string, done, total, available int)

func uniqueSplitDNSHosts(hosts []string) []string {
	return uniqueSplitDNSHostsWithProgress(hosts, nil)
}

func uniqueSplitDNSHostsWithProgress(hosts []string, onProgress func(done, total int)) []string {
	uniqueHosts := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	total := len(hosts)
	for index, host := range hosts {
		host = normalizeSplitHost(host)
		if host != "" {
			if _, ok := seen[host]; !ok {
				seen[host] = struct{}{}
				uniqueHosts = append(uniqueHosts, host)
			}
		}
		if onProgress != nil && (index%256 == 255 || index+1 == total) {
			onProgress(index+1, total)
		}
	}
	return uniqueHosts
}

func runSplitDNSBatch(
	hosts []string,
	maxWorkers int,
	timeout time.Duration,
	lookup func(context.Context, string) ([]netip.Addr, error),
) ([]splitDNSBatchResult, int) {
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
) ([]splitDNSBatchResult, int) {
	total := len(hosts)
	results := make([]splitDNSBatchResult, total)
	if total == 0 {
		return results, 0
	}
	if onProgress != nil {
		onProgress(stepName, 0, total, 0)
	}

	workers := min(total, max(1, maxWorkers))
	// 仅缓冲少量索引，不按域名总数建立一个同容量的字符串队列。
	jobs := make(chan int, min(total, workers*2))
	var (
		wg        sync.WaitGroup
		doneCount atomic.Int32
		availCnt  atomic.Int32
	)
	ipLimit := max(maxProxyIPFissionIPs, maxServerSplitIPs)
	for range workers {
		wg.Go(func() {
			for index := range jobs {
				host := hosts[index]
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				var addrs []netip.Addr
				var err error
				if lookup == nil {
					err = fmt.Errorf("DNS lookup function is nil")
				} else {
					addrs, err = lookup(ctx, host)
				}
				cancel()

				// 每个索引只由一个 worker 写入，不需要结果 map 和互斥锁。
				// 地址过滤只做一次，后续进度统计和裂变直接复用字符串结果。
				ips := filterAndMergeIPs(addrs, enableIPv6, ipLimit)
				results[index] = splitDNSBatchResult{ips: ips, err: err}

				if onProgress != nil {
					done := int(doneCount.Add(1))
					if len(ips) > 0 {
						availCnt.Add(1)
					}
					// 大规模域名只需周期性刷新进度；最后一个任务完成时始终推送精确 100%。
					if done%16 == 0 || done == total {
						onProgress(stepName, done, total, int(availCnt.Load()))
					}
				}
			}
		})
	}
	go func() {
		defer close(jobs)
		for index := range hosts {
			jobs <- index
		}
	}()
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
	return resolveUniqueSplitDNSHostsWithRetryProgress(
		uniqueHosts, maxWorkers, retryWorkers, enableIPv6, lookup, retryLookup, prepareRetry, onProgress,
	)
}

func resolveUniqueSplitDNSHostsWithRetryProgress(
	uniqueHosts []string,
	maxWorkers int,
	retryWorkers int,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
	retryLookup func(context.Context, string) ([]netip.Addr, error),
	prepareRetry func(),
	onProgress splitDNSProgressFunc,
) (map[string][]string, splitDNSResolveStats) {
	randomizeSplitDNSHostOrder(uniqueHosts)
	resolved := make(map[string][]string, min(len(uniqueHosts), 4096))
	stats := splitDNSResolveStats{total: len(uniqueHosts)}
	if len(uniqueHosts) == 0 {
		return resolved, stats
	}

	firstStarted := time.Now()
	firstResults, firstWorkers := runSplitDNSBatchWithProgress(
		uniqueHosts, maxWorkers, splitDNSLookupTimeout, enableIPv6, lookup, onProgress, "裂变 DNS 解析",
	)
	stats.firstDuration = time.Since(firstStarted)
	stats.firstWorkers = firstWorkers
	// 多数明确 NXDOMAIN 不再进入补充轮；先给小型缓冲，确有大量临时故障时再扩容。
	retryHosts := make([]string, 0, min(len(uniqueHosts), 2048))
	for index, host := range uniqueHosts {
		result := firstResults[index]
		ips := result.ips
		if errors.Is(result.err, context.DeadlineExceeded) {
			stats.firstTimeouts++
		}
		if len(ips) > 0 {
			resolved[host] = ips
			stats.firstSuccess++
			continue
		}
		// 失败域名不写入结果 map：map 中不存在与值为 nil 在裂变阶段语义相同，
		// 且失败项通常占绝大多数，省去大量无意义的 map entry。
		// 以过滤后的可用 IP 为准：即使 DNS 返回了 AAAA、私网、FakeIP 或其他
		// 被过滤地址，也应让另一组 DNS 有机会返回可用 IP。
		if result.err == nil || isSplitDNSRetryable(result.err) {
			retryHosts = append(retryHosts, host)
		} else if isDefinitiveSplitDNSMiss(result.err) {
			stats.definitiveMisses++
		}
	}
	// 第一轮结果已转换为 IP 字符串或确认失败，尽早释放原始 DNS 响应切片。
	firstResults = nil

	stats.retryCandidates = len(retryHosts)
	if len(retryHosts) > 0 {
		randomizeSplitDNSHostOrder(retryHosts)
		if prepareRetry != nil {
			prepareRetry()
		}
		if retryLookup == nil {
			retryLookup = lookup
		}
		retryStarted := time.Now()
		retryProgress := onProgress
		if onProgress != nil {
			// 补充轮显示累计命中，避免阶段切换时可用数量突然归零。
			retryProgress = func(stepName string, done, total, available int) {
				onProgress(stepName, done, total, stats.firstSuccess+available)
			}
		}
		secondResults, retryWorkerCount := runSplitDNSBatchWithProgress(
			retryHosts, retryWorkers, splitDNSRetryTimeout, enableIPv6, retryLookup, retryProgress, "裂变 DNS 补充",
		)
		stats.retryDuration = time.Since(retryStarted)
		stats.retryWorkers = retryWorkerCount
		for index, host := range retryHosts {
			result := secondResults[index]
			ips := result.ips
			if errors.Is(result.err, context.DeadlineExceeded) {
				stats.retryTimeouts++
			}
			if len(ips) > 0 {
				resolved[host] = ips
				stats.retrySuccess++
			} else if isDefinitiveSplitDNSMiss(result.err) {
				stats.definitiveMisses++
			}
		}
		secondResults = nil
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
	for index, host := range uniqueHosts {
		ips := results[index].ips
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

func expandProxyIPNodes(proxies []map[string]any, scanCount int, deduper *splitNodeDeduper, dnsResults map[string][]string) ([]map[string]any, int) {
	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	if scanCount <= 0 {
		return proxies, 0
	}

	// 直接扫描并展开，不再先为所有候选节点构造中间切片；大订阅通常只有
	// 极少数节点包含 ProxyIP 域名参数，避免中间候选结构随节点总量增长。
	var extra []map[string]any
	for _, mapping := range proxies[:scanCount] {
		optKey, fieldKey, opts, origVal := extractProxyIPOpt(mapping)
		if optKey == "" {
			continue
		}
		match := reProxyIPParam.FindStringSubmatch(origVal)
		if len(match) != 2 {
			continue
		}
		entries := parseProxyIPEntries(match[1])
		if len(entries) == 0 {
			continue
		}

		subURL, _ := mapping["sub_url"].(string)
		fromLocalHistory := proxyutils.IsLocalHistorySource(subURL)
		baseName := cleanSplitBaseName(mapping)
		spawned := 0
		for _, entry := range entries {
			if spawned >= maxProxyIPFissionIPs {
				break
			}
			for _, ip := range dnsResults[normalizeSplitHost(entry.host)] {
				if spawned >= maxProxyIPFissionIPs {
					break
				}
				newTarget := formatProxyIPTarget(ip, entry)
				newVal := strings.Replace(origVal, match[1], newTarget, 1)

				cloned := maps.Clone(mapping)
				delete(cloned, "history_score")
				if fromLocalHistory {
					delete(cloned, "sub_url")
					delete(cloned, "sub_tag")
				}
				newOpts := maps.Clone(opts)
				newOpts[fieldKey] = newVal
				cloned[optKey] = newOpts
				cloned["name"] = fmt.Sprintf("%s#%s", baseName, ip)

				if deduper == nil || deduper.Add(cloned) {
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

func expandServerNodes(proxies []map[string]any, scanCount int, deduper *splitNodeDeduper, dnsResults map[string][]string) ([]map[string]any, int) {
	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	if scanCount == 0 {
		return proxies, 0
	}

	// 不再为百万节点额外建立 serverCandidate 切片（约 24 MB 以上的临时数据）；
	// 直接遍历原始区间，新增节点仍暂存到 extra，避免扩容影响遍历范围。
	var extra []map[string]any
	for i := 0; i < scanCount; i++ {
		mapping := proxies[i]
		server, _ := mapping["server"].(string)
		server = strings.TrimSpace(server)
		trimmed := strings.TrimPrefix(strings.TrimSuffix(server, "]"), "[")
		if server == "" || strings.EqualFold(server, "localhost") || net.ParseIP(trimmed) != nil {
			continue
		}

		ips := dnsResults[normalizeSplitHost(server)]
		if len(ips) == 0 {
			continue
		}

		subURL, _ := mapping["sub_url"].(string)
		fromLocalHistory := proxyutils.IsLocalHistorySource(subURL)
		baseName := cleanSplitBaseName(mapping)

		for _, ip := range ips {
			cloned := maps.Clone(mapping)
			delete(cloned, "history_score")
			if fromLocalHistory {
				delete(cloned, "sub_url")
				delete(cloned, "sub_tag")
			}
			preserveDomainMetadataOnServerSplit(cloned, server)
			// mihomo 的 server 字段对 IPv6 不带中括号。
			cloned["server"] = ip
			cloned["name"] = fmt.Sprintf("%s#%s", baseName, ip)

			if deduper == nil || deduper.Add(cloned) {
				extra = append(extra, cloned)
			}
		}
	}

	if len(extra) == 0 {
		return proxies, 0
	}
	return append(proxies, extra...), len(extra)
}
