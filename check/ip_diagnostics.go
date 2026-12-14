// Package check 的 IP 位置交叉核验诊断与调试日志。
package check

import (
	"log/slog"
	"net"
	"strings"

	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

// countryTagCFRegion 从已有国家标签中读取 Cloudflare 国家段；¹⁺ 表示 CF 与首段实际国家相同。
func countryTagCFRegion(tag string) string {
	tag = strings.ToUpper(strings.TrimSpace(tag))
	if len(tag) < 2 {
		return ""
	}
	tail := tag[2:]
	if match := reCountryTagCFRegion.FindStringSubmatch(tail); len(match) > 1 {
		return match[1]
	}
	if strings.Contains(tail, "¹⁺") {
		return tag[:2]
	}
	return ""
}

func hasIPGeoSourceConflict(diag proxyutils.ProxyCountryDiagnostics) bool {
	regions := make(map[string]string, 3)
	add := func(name, region string) {
		region = strings.ToUpper(strings.TrimSpace(region))
		if isValidRegionCode(region) {
			regions[name] = region
		}
	}
	add("maxmind", diag.MMDBCountry)
	add("geo_api", diag.GeoAPICountry)
	add("isp_api", diag.ISPRegion)
	return hasIndependentRegionConflict(regions)
}

func mediaSourcesConflictWithIP(mediaSources map[string]string, ipRegion string) bool {
	ipRegion = strings.ToUpper(strings.TrimSpace(ipRegion))
	if !isValidRegionCode(ipRegion) {
		return false
	}
	for _, region := range mediaSources {
		if !strings.EqualFold(region, ipRegion) {
			return true
		}
	}
	return false
}

func mergeProxyCountryDiagnostics(dst *proxyutils.ProxyCountryDiagnostics, src proxyutils.ProxyCountryDiagnostics) {
	if dst == nil {
		return
	}
	if src.Method != "" {
		dst.Method = src.Method
	}
	if src.IP != "" {
		dst.IP = src.IP
	}
	if src.IPAPISource != "" {
		dst.IPAPISource = src.IPAPISource
	}
	if src.GeoAPISource != "" {
		dst.GeoAPISource = src.GeoAPISource
	}
	if src.GeoLookupStage != "" {
		dst.GeoLookupStage = src.GeoLookupStage
	}
	if src.CountrySource != "" {
		dst.CountrySource = src.CountrySource
	}
	if src.CountryResolutionSource != "" {
		dst.CountryResolutionSource = src.CountryResolutionSource
	}
	if src.MMDBCountry != "" {
		dst.MMDBCountry = src.MMDBCountry
	}
	if src.GeoAPICountry != "" {
		dst.GeoAPICountry = src.GeoAPICountry
	}
	if src.ISPSource != "" {
		dst.ISPSource = src.ISPSource
	}
	if src.ISPRegion != "" {
		dst.ISPRegion = src.ISPRegion
	}
	if src.ISPType != "" {
		dst.ISPType = src.ISPType
	}
	if src.CFTraceRegion != "" {
		dst.CFTraceRegion = src.CFTraceRegion
	}
	if src.CFTraceIP != "" {
		dst.CFTraceIP = src.CFTraceIP
	}
	if src.Fallback != "" {
		dst.Fallback = src.Fallback
	}
	dst.IsCDN = src.IsCDN
	dst.IPAPIAttempts = appendUniqueDiagnosticValues(dst.IPAPIAttempts, src.IPAPIAttempts...)
	dst.GeoAPIAttempts = appendUniqueDiagnosticValues(dst.GeoAPIAttempts, src.GeoAPIAttempts...)
	dst.ISPAPIAttempts = appendUniqueDiagnosticValues(dst.ISPAPIAttempts, src.ISPAPIAttempts...)
}

func appendUniqueDiagnosticValues(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, value := range dst {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}

func traceIPDiffersFromDetectedIP(result Result, detectedIP string) bool {
	detected := net.ParseIP(strings.TrimSpace(detectedIP))
	if detected == nil {
		return false
	}
	traceIP, _, conflict := cloudflareTraceIP(result)
	return conflict || (traceIP != "" && !detected.Equal(net.ParseIP(traceIP)))
}

func countryResolutionSource(diag proxyutils.ProxyCountryDiagnostics, beforeRegion, afterRegion, mediaRegion string) string {
	if diag.CountryResolutionSource != "" {
		return diag.CountryResolutionSource
	}
	if diag.CountrySource != "" {
		return diag.CountrySource
	}
	if isValidRegionCode(afterRegion) && strings.EqualFold(afterRegion, mediaRegion) &&
		(!isValidRegionCode(beforeRegion) || !strings.EqualFold(beforeRegion, afterRegion)) {
		return "cross-platform-media-consensus"
	}
	return ""
}

func countMediaRegionVotes(sources map[string]string) map[string]int {
	votes := make(map[string]int)
	for _, region := range sources {
		region = strings.ToUpper(strings.TrimSpace(region))
		if isValidRegionCode(region) {
			votes[region]++
		}
	}
	return votes
}

func selectedIPAPIResultIP(diag proxyutils.ProxyCountryDiagnostics) string {
	source := strings.ToLower(strings.TrimSpace(diag.IPAPISource))
	if source == "" || strings.Contains(source, "cdn-cgi/trace") {
		return ""
	}
	return diag.IP
}

func selectedGeoAPIResultIP(diag proxyutils.ProxyCountryDiagnostics) string {
	if strings.TrimSpace(diag.GeoAPISource) == "" {
		return ""
	}
	return diag.IP
}

// logIPLocationDiscrepancy 仅在位置来源冲突、标签修正或节点类型受到挑战时输出 Debug。

func logIPLocationDiscrepancy(result *Result, beforeTag string) {
	if result == nil {
		return
	}
	diag := result.IPDiagnostics
	ipRegionBefore := ""
	if len(beforeTag) >= 2 && isValidRegionCode(beforeTag[:2]) {
		ipRegionBefore = strings.ToUpper(beforeTag[:2])
	}
	ipRegionAfter := ""
	if len(result.CountryCodeTag) >= 2 && isValidRegionCode(result.CountryCodeTag[:2]) {
		ipRegionAfter = strings.ToUpper(result.CountryCodeTag[:2])
	}
	mediaSources := independentPlatformRegionSources(*result, diag.ISPRegion)
	mediaRegion := inferIndependentPlatformRegionWithISP(*result, diag.ISPRegion)
	mediaSourceConflict := hasIndependentRegionConflict(mediaSources)
	cfRegion := cloudflareRegion(*result)
	openaiRegion := strings.ToUpper(strings.TrimSpace(result.OpenaiRegion))
	claudeRegion := strings.ToUpper(strings.TrimSpace(result.ClaudeRegion))
	traceRegions := make(map[string]struct{}, 3)
	for _, region := range []string{openaiRegion, claudeRegion, strings.ToUpper(strings.TrimSpace(result.XRegion)), strings.ToUpper(strings.TrimSpace(diag.CFTraceRegion))} {
		if isValidRegionCode(region) {
			traceRegions[region] = struct{}{}
		}
	}
	traceConflict := len(traceRegions) > 1
	traceIP, traceIPSource, traceIPConflict := cloudflareTraceIP(*result)
	traceIPMismatch := traceIPDiffersFromDetectedIP(*result, diag.IP)
	cfTagRegionBefore := countryTagCFRegion(beforeTag)
	cfTagRegionMismatch := cfTagRegionBefore != "" && cfRegion != "" && cfTagRegionBefore != cfRegion
	ipMismatch := mediaRegion != "" && ((ipRegionBefore != "" && ipRegionBefore != mediaRegion) || (ipRegionAfter != "" && ipRegionAfter != mediaRegion))
	mediaIPMismatch := mediaSourcesConflictWithIP(mediaSources, ipRegionBefore) || mediaSourcesConflictWithIP(mediaSources, ipRegionAfter)
	ipGeoSourceConflict := hasIPGeoSourceConflict(diag)
	mediaFilledMissingIPLocation := ipRegionBefore == "" && ipRegionAfter != "" && mediaRegion == ipRegionAfter && diag.CountryResolutionSource != ""
	localISPFilled := strings.EqualFold(strings.TrimSpace(beforeTag), "Local ISP") && ipRegionAfter != "" && mediaRegion == ipRegionAfter
	badCFOverturned := strings.Contains(beforeTag, "⁻¹") && (result.Openai || result.OpenaiWeb) && result.Claude
	traceChallengesNodeWithoutCF := strings.HasSuffix(beforeTag, "²") && (traceConflict ||
		(isValidRegionCode(openaiRegion) && isValidRegionCode(claudeRegion) && openaiRegion == claudeRegion && openaiRegion != ipRegionBefore))
	fallbackUsed := mediaFilledMissingIPLocation || localISPFilled

	if !ipMismatch && !mediaIPMismatch && !ipGeoSourceConflict && !mediaSourceConflict && !traceConflict && !cfTagRegionMismatch && !badCFOverturned && !traceChallengesNodeWithoutCF && !fallbackUsed && !traceIPConflict && !traceIPMismatch {
		return
	}

	slog.Debug("跨平台 IP 位置核验诊断",
		"node", proxyName(result.Proxy),
		"ip", diag.IP,
		"ip_present", diag.IP != "",
		"ip_detection_method", diag.Method,
		"ip_country_before", ipRegionBefore,
		"ip_country_after", ipRegionAfter,
		"country_tag_after", result.CountryCodeTag,
		"media_consensus", mediaRegion,
		"media_consensus_votes", countMediaRegionVotes(mediaSources),
		"media_source_regions", mediaSources,
		"media_source_conflict", mediaSourceConflict,
		"media_ip_mismatch", mediaIPMismatch,
		"ip_geo_source_conflict", ipGeoSourceConflict,
		"google_region", googleRegion(*result),
		"youtube_page_region", result.YoutubePageRegion,
		"youtube_cn_hidden_mark", result.YoutubeCNMarked,
		"youtube_premium_unsupported", result.YoutubePremiumUnsupported,
		"google_policy_region", result.GooglePolicyRegion,
		"gemini_region", result.Gemini.Region,
		"gemini_access", result.Gemini.Access,
		"copilot_region", result.CopilotRegion,
		"netflix_region", result.NetflixRegion,
		"tiktok_region", result.TikTok,
		"spotify_region", result.SpotifyRegion,
		"disney_region", result.DisneyRegion,
		"muse_region", result.MuseRegion,
		"isp_region", diag.ISPRegion,
		"isp_source", diag.ISPSource,
		"isp_api_attempts", diag.ISPAPIAttempts,
		"isp_type", diag.ISPType,
		"ip_api", diag.IPAPISource, // 兼容旧日志字段：最终选中的 IPAPI。
		"ip_api_selected", diag.IPAPISource,
		"ip_api_result_ip", selectedIPAPIResultIP(diag),
		"ip_api_attempts", diag.IPAPIAttempts,
		"geo_api", diag.GeoAPISource, // 兼容旧日志字段：最终选中的 GeoAPI。
		"geo_api_selected", diag.GeoAPISource,
		"geo_api_result_ip", selectedGeoAPIResultIP(diag),
		"geo_api_result_country", diag.GeoAPICountry,
		"geo_api_attempts", diag.GeoAPIAttempts,
		"geo_stage", diag.GeoLookupStage,
		"country_source", diag.CountrySource, // IPInfo 原始来源，不代表媒体纠正后的最终来源。
		"country_resolution_source", countryResolutionSource(diag, ipRegionBefore, ipRegionAfter, mediaRegion),
		"maxmind_country", diag.MMDBCountry,
		"geo_api_country", diag.GeoAPICountry,
		"is_cdn", diag.IsCDN,
		"cloudflare_trace_region", cfRegion,
		"ip_country_cf_tag_before", cfTagRegionBefore,
		"cf_tag_region_mismatch", cfTagRegionMismatch,
		"ipinfo_cf_trace_region", diag.CFTraceRegion,
		"ipinfo_cf_trace_ip", diag.CFTraceIP,
		"gpt_trace_region", openaiRegion,
		"claude_trace_region", claudeRegion,
		"gpt_trace_ip", result.OpenaiTraceIP,
		"claude_trace_ip", result.ClaudeTraceIP,
		"trace_ip_candidate", traceIP,
		"trace_ip_source", traceIPSource,
		"trace_ip_conflict", traceIPConflict,
		"trace_ip_vs_detected_ip_mismatch", traceIPMismatch,
		"trace_conflict", traceConflict,
		"trace_regions", traceRegions,
		"bad_cf_node_overturned", badCFOverturned,
		"node_without_cf_challenged", traceChallengesNodeWithoutCF,
		"fallback", diag.Fallback,
		"local_isp_location_filled", localISPFilled,
	)
}

// logTraceIPConflictSkipped 记录 Trace IP 之间不一致、因此跳过回退补齐的诊断信息。
func logTraceIPConflictSkipped(result *Result) {
	if result == nil {
		return
	}
	slog.Debug("Cloudflare Trace IP 不一致，跳过 IP 补齐",
		"node", proxyName(result.Proxy),
		"gpt_ip", result.OpenaiTraceIP,
		"claude_ip", result.ClaudeTraceIP,
	)
}
