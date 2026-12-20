// Package check 节点裂变逻辑（ProxyIP 域名裂变 & Server 域名裂变）
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sinspired/subs-check-pro/v3/config"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

const (
	maxProxyIPFissionIPs = 8
	maxServerSplitIPs    = 8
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

	var keyMu sync.Mutex

	if config.GlobalConfig.ProxyIPSplit {
		CurrentStepName.Store("ProxyIP 裂变解析")
		var added int
		proxies, added = expandProxyIPNodes(proxies, origCount, existingKeys, &keyMu)
		if added > 0 {
			slog.Info("ProxyIP 裂变新增节点", "新增", added, "总数量", len(proxies))
		}
	}

	if config.GlobalConfig.ServerSplit {
		CurrentStepName.Store("Server 域名裂变解析")
		scanCount := origCount
		if config.GlobalConfig.CrossSplit {
			// 开启级联裂变时，同时扫描前面 ProxyIP 裂变出的新节点，做乘积展开
			scanCount = len(proxies)
		}
		var added int
		proxies, added = expandServerNodes(proxies, scanCount, existingKeys, &keyMu)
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

func queryDoHRecord(httpClient *http.Client, host string, qtype int) ([]netip.Addr, error) {
	apiURL := fmt.Sprintf("https://dns.google/resolve?name=%s&type=%d", url.QueryEscape(host), qtype)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	var dohResp struct {
		Status int `json:"Status"`
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.Unmarshal(body, &dohResp); err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	for _, ans := range dohResp.Answer {
		if ans.Type != qtype {
			continue
		}
		if addr, err := netip.ParseAddr(strings.TrimSpace(ans.Data)); err == nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs, nil
}

func resolveProxyIPOverDoH(httpClient *http.Client, host string, enableIPv6 bool) ([]string, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return filterAndMergeIPs([]netip.Addr{addr}, enableIPv6, maxProxyIPFissionIPs), nil
	}

	var (
		v4Addrs []netip.Addr
		v6Addrs []netip.Addr
		v4Err   error
		v6Err   error
		wg      sync.WaitGroup
	)
	wg.Go(func() {
		v4Addrs, v4Err = queryDoHRecord(httpClient, host, 1) // A
	})
	if enableIPv6 {
		wg.Go(func() {
			v6Addrs, v6Err = queryDoHRecord(httpClient, host, 28) // AAAA
		})
	}
	wg.Wait()

	all := make([]netip.Addr, 0, len(v4Addrs)+len(v6Addrs))
	all = append(all, v4Addrs...)
	all = append(all, v6Addrs...)
	ips := filterAndMergeIPs(all, enableIPv6, maxProxyIPFissionIPs)
	if len(ips) == 0 {
		if v4Err != nil {
			return nil, v4Err
		}
		if v6Err != nil {
			return nil, v6Err
		}
	}
	return ips, nil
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

func expandProxyIPNodes(proxies []map[string]any, scanCount int, existingKeys map[string]struct{}, keyMu *sync.Mutex) ([]map[string]any, int) {
	type fissionCandidate struct {
		mapping  map[string]any
		optKey   string
		fieldKey string
		opts     map[string]any
		origVal  string
		rawParam string
		entries  []proxyIPEntry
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

	var (
		cacheMu    sync.Mutex
		hostLocks  sync.Map
		ipCache    = make(map[string][]string)
		idxAtom    atomic.Int64
		extra      []map[string]any
		enableIPv6 = config.GlobalConfig.EnableIPv6
	)
	idxAtom.Store(-1)

	getHostLock := func(host string) *sync.Mutex {
		v, _ := hostLocks.LoadOrStore(host, &sync.Mutex{})
		return v.(*sync.Mutex)
	}

	resolveWithCache := func(c fissionCandidate, host string) []string {
		mu := getHostLock(host)
		mu.Lock()
		defer mu.Unlock()

		cacheMu.Lock()
		ips, cached := ipCache[host]
		cacheMu.Unlock()
		if cached {
			return ips
		}

		cli := CreateClient(c.mapping)
		if cli == nil {
			return nil
		}
		defer cli.Close()

		dohClient := &http.Client{
			Transport: cli.Transport,
			Timeout:   5 * time.Second,
		}
		if resolved, err := resolveProxyIPOverDoH(dohClient, host, enableIPv6); err == nil && len(resolved) > 0 {
			cacheMu.Lock()
			ipCache[host] = resolved
			cacheMu.Unlock()
			slog.Debug("ProxyIP 域名解析成功", "host", host, "ipv6", enableIPv6, "ips", resolved)
			return resolved
		} else {
			slog.Debug("ProxyIP 域名解析失败", "name", proxyName(c.mapping), "host", host, "error", err)
		}
		return nil
	}

	workers := min(len(candidates), max(1, min(config.GlobalConfig.Concurrent, 16)))
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := idxAtom.Add(1)
				if i >= int64(len(candidates)) {
					return
				}
				c := candidates[i]
				subURL, _ := c.mapping["sub_url"].(string)
				fromLocalHistory := proxyutils.IsLocalHistorySource(subURL)
				baseName := cleanSplitBaseName(c.mapping)

				spawned := 0
				for _, entry := range c.entries {
					if spawned >= maxProxyIPFissionIPs {
						break
					}
					ips := resolveWithCache(c, entry.host)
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
						keyMu.Lock()
						if _, exists := existingKeys[key]; !exists {
							existingKeys[key] = struct{}{}
							extra = append(extra, cloned)
							spawned++
						}
						keyMu.Unlock()
					}
				}
			}
		})
	}
	wg.Wait()

	if len(extra) == 0 {
		return proxies, 0
	}
	return append(proxies, extra...), len(extra)
}

// ==================== 2. Server 域名裂变（兼容 IPv4 / IPv6） ====================

func resolveServerHostIPs(ctx context.Context, host string, enableIPv6 bool) ([]string, error) {
	network := "ip4"
	if enableIPv6 {
		network = "ip"
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, network, host)
	if err != nil {
		return nil, err
	}
	return filterAndMergeIPs(addrs, enableIPv6, maxServerSplitIPs), nil
}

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

func expandServerNodes(proxies []map[string]any, scanCount int, existingKeys map[string]struct{}, keyMu *sync.Mutex) ([]map[string]any, int) {
	type serverCandidate struct {
		mapping map[string]any
		server  string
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

	var (
		cacheMu    sync.Mutex
		hostLocks  sync.Map
		ipCache    = make(map[string][]string)
		idxAtom    atomic.Int64
		extra      []map[string]any
		enableIPv6 = config.GlobalConfig.EnableIPv6
	)
	idxAtom.Store(-1)

	getHostLock := func(host string) *sync.Mutex {
		v, _ := hostLocks.LoadOrStore(host, &sync.Mutex{})
		return v.(*sync.Mutex)
	}

	resolveWithCache := func(host string) []string {
		mu := getHostLock(host)
		mu.Lock()
		defer mu.Unlock()

		cacheMu.Lock()
		ips, cached := ipCache[host]
		cacheMu.Unlock()
		if cached {
			return ips
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if resolved, err := resolveServerHostIPs(ctx, host, enableIPv6); err == nil && len(resolved) > 0 {
			cacheMu.Lock()
			ipCache[host] = resolved
			cacheMu.Unlock()
			slog.Debug("Server 域名解析成功", "host", host, "ipv6", enableIPv6, "ips", resolved)
			return resolved
		} else if err != nil {
			slog.Debug("Server 域名解析失败", "host", host, "error", err)
		}
		return nil
	}

	workers := min(len(candidates), max(1, min(config.GlobalConfig.Concurrent, 32)))
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := idxAtom.Add(1)
				if i >= int64(len(candidates)) {
					return
				}
				c := candidates[i]
				ips := resolveWithCache(c.server)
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
					// mihomo 的 server 字段对 IPv6 不带中括号
					cloned["server"] = ip
					cloned["name"] = fmt.Sprintf("%s#%s", baseName, ip)

					key := splitDedupKey(cloned)
					keyMu.Lock()
					if _, exists := existingKeys[key]; !exists {
						existingKeys[key] = struct{}{}
						extra = append(extra, cloned)
					}
					keyMu.Unlock()
				}
			}
		})
	}
	wg.Wait()

	if len(extra) == 0 {
		return proxies, 0
	}
	return append(proxies, extra...), len(extra)
}