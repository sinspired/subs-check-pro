// Package proxies 的出口位置诊断数据结构与合并辅助函数。
package proxies

import "github.com/sinspired/checkip/pkg/ipinfo"

// ProxyCountryDiagnostics 只用于冲突诊断，不写入节点标签，也不包含 API Key。
type ProxyCountryDiagnostics struct {
	Attempted               bool
	Method                  string
	IPAPISource             string   // 最终成功提供出口 IP 的 IPAPI，不是尝试列表。
	IPAPIAttempts           []string // 本次位置查询尝试过的 IPAPI 来源。
	GeoAPISource            string   // 最终成功提供地理位置结果的 GeoAPI；MaxMind 命中时通常为空。
	GeoAPIAttempts          []string // 本次查询记录到的 GeoAPI / 辅助预检来源尝试。
	GeoLookupStage          string
	CountrySource           string // IPInfo 原始查询来源。
	CountryResolutionSource string // 最终国家码来源；跨平台纠正时与原始来源分开记录。
	MMDBCountry             string
	GeoAPICountry           string
	IP                      string
	IsCDN                   bool
	CFTraceRegion           string
	CFTraceIP               string
	ISPSource               string
	ISPAPIAttempts          []string
	ISPRegion               string
	ISPType                 string
	Fallback                string
}

func (d *ProxyCountryDiagnostics) merge(info ipinfo.GeoIPDiagnostics) {
	if info.IPAPISource != "" {
		d.IPAPISource = info.IPAPISource
	}
	if len(info.IPAPIAttempts) > 0 {
		d.IPAPIAttempts = appendUniqueHosts(d.IPAPIAttempts, info.IPAPIAttempts...)
	}
	if info.GeoAPISource != "" {
		d.GeoAPISource = info.GeoAPISource
	}
	if len(info.GeoAPIAttempts) > 0 {
		d.GeoAPIAttempts = appendUniqueHosts(d.GeoAPIAttempts, info.GeoAPIAttempts...)
	}
	if info.GeoLookupStage != "" {
		d.GeoLookupStage = info.GeoLookupStage
	}
	if info.CountrySource != "" {
		d.CountrySource = info.CountrySource
	}
	if info.MaxMindCountry != "" {
		d.MMDBCountry = info.MaxMindCountry
	}
	if info.GeoAPICountry != "" {
		d.GeoAPICountry = info.GeoAPICountry
	}
	if info.IP != "" {
		d.IP = info.IP
		d.IsCDN = info.IsCDN
	}
	if info.CFTraceRegion != "" {
		d.CFTraceRegion = info.CFTraceRegion
	}
	if info.CFTraceIP != "" {
		d.CFTraceIP = info.CFTraceIP
	}
	if info.ISPSource != "" {
		d.ISPSource = info.ISPSource
	}
	if len(info.ISPAPIAttempts) > 0 {
		d.ISPAPIAttempts = appendUniqueHosts(d.ISPAPIAttempts, info.ISPAPIAttempts...)
	}
	if info.ISPCountry != "" {
		d.ISPRegion = info.ISPCountry
	}
	if info.ISPType != "" {
		d.ISPType = info.ISPType
	}
}

// appendUniqueHosts 合并诊断阶段的 API 主机列表，避免重试时重复刷屏。
func appendUniqueHosts(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, value := range dst {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}
