// Package check 节点裂变逻辑（ProxyIP 域名裂变 & Server 域名裂变）
package check

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/resolver"
	"github.com/sinspired/subs-check-pro/v3/config"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

const (
	maxProxyIPFissionIPs   = 8
	maxServerSplitIPs      = 8
	maxSplitDNSConcurrency = 256
	splitDNSLookupTimeout  = 5 * time.Second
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
	CurrentStepName.Store("域名裂变 DNS 解析")
	dnsHosts := collectSplitDNSHosts(proxies, origCount)
	dnsResults := resolveSplitDNSHosts(dnsHosts)

	if config.GlobalConfig.ProxyIPSplit {
		CurrentStepName.Store("ProxyIP 裂变解析")
		var added int
		proxies, added = expandProxyIPNodes(proxies, origCount, existingKeys, dnsResults)
		if added > 0 {
			slog.Info("ProxyIP 裂变新增节点", "新增", added, "总数量", len(proxies))
		}
	}

	if config.GlobalConfig.ServerSplit {
		CurrentStepName.Store("Server 域名裂变解析")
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
		if !addr.IsValid() || !addr.IsGlobalUnicast() ||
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

// splitDNSResolver 优先使用 Mihomo 的代理节点域名 Resolver。
// 该 Resolver 会应用 proxy-server-nameserver 和 proxy-server-nameserver-policy；
// 未配置专用 Resolver 时回退到 DefaultResolver，再回退到系统 Resolver。
func splitDNSResolver() resolver.Resolver {
	if r := resolver.ProxyServerHostResolver; r != nil && r.Invalid() {
		return r
	}
	if r := resolver.DefaultResolver; r != nil && r.Invalid() {
		return r
	}
	return resolver.SystemResolver
}

// collectSplitDNSHosts 一次收集 ProxyIP、Server 和级联裂变涉及的所有域名。
// ProxyIP 裂变生成的节点会继承原节点 server，因此原始节点中的 server 域名已覆盖级联所需查询。
func collectSplitDNSHosts(proxies []map[string]any, scanCount int) []string {
	if scanCount > len(proxies) {
		scanCount = len(proxies)
	}
	if scanCount <= 0 {
		return nil
	}

	seen := make(map[string]struct{}, scanCount*2)
	hosts := make([]string, 0, scanCount*2)
	addHost := func(host string) {
		host = normalizeSplitHost(host)
		if host == "" || net.ParseIP(host) != nil {
			return
		}
		if _, ok := seen[host]; ok {
			return
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}

	for _, mapping := range proxies[:scanCount] {
		if config.GlobalConfig.ProxyIPSplit {
			_, _, _, origVal := extractProxyIPOpt(mapping)
			if origVal != "" {
				if match := reProxyIPParam.FindStringSubmatch(origVal); len(match) == 2 {
					for _, entry := range parseProxyIPEntries(match[1]) {
						addHost(entry.host)
					}
				}
			}
		}
		if config.GlobalConfig.ServerSplit {
			server, _ := mapping["server"].(string)
			server = strings.TrimSpace(strings.Trim(server, "[]"))
			if !strings.EqualFold(server, "localhost") {
				addHost(server)
			}
		}
	}
	return hosts
}

// resolveSplitDNSHosts 用同一个 Mihomo Resolver 和共享 Worker Pool 解析所有裂变域名。
// 每个规范化域名只查询一次，成功和失败都会写入本轮结果集，避免失败后被其他节点重复请求。
func resolveSplitDNSHosts(hosts []string) map[string][]string {
	r := splitDNSResolver()
	if r == nil {
		slog.Warn("Mihomo DNS Resolver 尚未初始化，跳过域名裂变解析")
		return make(map[string][]string)
	}

	started := time.Now()
	resolved, success, workers := resolveSplitDNSHostsWith(
		hosts,
		maxSplitDNSConcurrency,
		config.GlobalConfig.EnableIPv6,
		func(ctx context.Context, host string) ([]netip.Addr, error) {
			return resolver.LookupIPWithResolver(ctx, host, r)
		},
	)

	slog.Info("域名裂变 DNS 解析完成",
		"唯一域名", len(resolved),
		"成功", success,
		"并发", workers,
		"耗时", time.Since(started).Round(time.Millisecond))
	return resolved
}

// resolveSplitDNSHostsWith 是共享 DNS Worker Pool 的可测试实现。
// 输入域名会先规范化、去重；无论成功还是失败，每个域名在本轮都只查询一次。
func resolveSplitDNSHostsWith(
	hosts []string,
	maxWorkers int,
	enableIPv6 bool,
	lookup func(context.Context, string) ([]netip.Addr, error),
) (map[string][]string, int, int) {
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

	resolved := make(map[string][]string, len(uniqueHosts))
	if len(uniqueHosts) == 0 {
		return resolved, 0, 0
	}

	workers := min(len(uniqueHosts), max(1, maxWorkers))
	jobs := make(chan string, len(uniqueHosts))
	for _, host := range uniqueHosts {
		jobs <- host
	}
	close(jobs)

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		success int
	)
	for range workers {
		wg.Go(func() {
			for host := range jobs {
				ctx, cancel := context.WithTimeout(context.Background(), splitDNSLookupTimeout)
				var addrs []netip.Addr
				var err error
				if lookup == nil {
					err = fmt.Errorf("DNS lookup function is nil")
				} else {
					addrs, err = lookup(ctx, host)
				}
				cancel()

				var ips []string
				if err == nil {
					ips = filterAndMergeIPs(addrs, enableIPv6, max(maxProxyIPFissionIPs, maxServerSplitIPs))
					if len(ips) > 0 {
						mu.Lock()
						success++
						mu.Unlock()
					}
				} else {
					slog.Debug("域名裂变 DNS 解析失败", "host", host, "error", err)
				}

				mu.Lock()
				resolved[host] = ips // nil/空结果也缓存，当前裂变轮次不再重复查询
				mu.Unlock()
			}
		})
	}
	wg.Wait()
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
