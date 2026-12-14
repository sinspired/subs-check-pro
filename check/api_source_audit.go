package check

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
)

const (
	apiAuditMinAttempts      = 8
	apiAuditMinEvidence      = 3
	apiAuditMinMismatchRate  = 0.60
	apiAuditEvidenceMismatch = uint8(1 << 0)
	apiAuditEvidenceMatch    = uint8(1 << 1)
	apiAuditSampleLimit      = 4
)

// apiSourceAudit 汇总整轮检测中实际尝试和最终命中的 IPAPI/GeoAPI。
// 仅使用可交叉验证的唯一 IP 计算来源异常率，避免同一出口 IP 的重复订阅节点放大问题。
type apiSourceAudit struct {
	mu      sync.Mutex
	ipAPIs  map[string]*apiProviderAudit
	geoAPIs map[string]*apiProviderAudit
}

type apiProviderAudit struct {
	attempts  int
	selected  int
	uniqueIPs map[string]struct{}
	// evidence 的 key 是唯一出口 IP。bitset 用于排除同一 IP 在不同节点上
	// 同时出现“匹配”和“不匹配”的矛盾观察。
	evidence map[string]uint8
	samples  map[string]struct{}
}

type apiProviderAssessment struct {
	status           string
	uniqueIPs        int
	validatedIPs     int
	mismatchIPs      int
	matchedIPs       int
	mismatchRate     float64
	sampleMismatches []string
}

func newAPISourceAudit() *apiSourceAudit {
	return &apiSourceAudit{
		ipAPIs:  make(map[string]*apiProviderAudit),
		geoAPIs: make(map[string]*apiProviderAudit),
	}
}

func newAPIProviderAudit() *apiProviderAudit {
	return &apiProviderAudit{
		uniqueIPs: make(map[string]struct{}),
		evidence:  make(map[string]uint8),
		samples:   make(map[string]struct{}),
	}
}

func normalizeAuditIP(value string) (string, int) {
	parsed := net.ParseIP(strings.TrimSpace(value))
	if parsed == nil {
		return "", 0
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String(), 4
	}
	return parsed.String(), 6
}

func normalizeAuditSource(value string) string {
	host := strings.ToLower(strings.TrimSpace(value))
	if host == "" || strings.Contains(host, "cdn-cgi/trace") {
		return ""
	}
	switch host {
	case "chatgpt", "claude", "chatgpt+claude":
		// Cloudflare Trace 来源标签不是 IPAPI 域名，避免被整轮审计误计为接口。
		return ""
	}
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if slash := strings.IndexByte(host, '/'); slash >= 0 {
		host = host[:slash]
	}
	return strings.TrimSpace(host)
}

func (s *apiSourceAudit) ensureProvider(geo bool, source string) *apiProviderAudit {
	source = normalizeAuditSource(source)
	if source == "" {
		return nil
	}
	providers := s.ipAPIs
	if geo {
		providers = s.geoAPIs
	}
	provider := providers[source]
	if provider == nil {
		provider = newAPIProviderAudit()
		providers[source] = provider
	}
	return provider
}

func (p *apiProviderAudit) addEvidence(ip string, mismatch bool, sample string) {
	if p == nil || ip == "" {
		return
	}
	flag := apiAuditEvidenceMatch
	if mismatch {
		flag = apiAuditEvidenceMismatch
	}
	p.evidence[ip] |= flag
	if mismatch && sample != "" {
		p.samples[sample] = struct{}{}
	}
}

// Record 必须在每个节点完成位置核验后调用，而不是只在异常日志触发时调用。
func (a *apiSourceAudit) Record(result Result) {
	if a == nil {
		return
	}
	diag := result.IPDiagnostics
	ip, ipFamily := normalizeAuditIP(diag.IP)
	mediaRegion := inferIndependentPlatformRegionWithISP(result, diag.ISPRegion)

	a.mu.Lock()
	defer a.mu.Unlock()

	// IPAPI：尝试列表记录所有探测过的端点，IPAPISource 只记录最终真正返回 IP 的端点。
	seenIPAttempts := make(map[string]struct{}, len(diag.IPAPIAttempts))
	for _, attempt := range diag.IPAPIAttempts {
		host := normalizeAuditSource(attempt)
		if host == "" {
			continue
		}
		if _, exists := seenIPAttempts[host]; exists {
			continue
		}
		seenIPAttempts[host] = struct{}{}
		if provider := a.ensureProvider(false, host); provider != nil {
			provider.attempts++
		}
	}
	ipSource := normalizeAuditSource(diag.IPAPISource)
	if ipSource != "" {
		provider := a.ensureProvider(false, ipSource)
		if _, attempted := seenIPAttempts[ipSource]; !attempted {
			provider.attempts++
		}
		provider.selected++
		if ip != "" {
			provider.uniqueIPs[ip] = struct{}{}
		}
		// 只有 GPT 与 Claude 两个独立 Trace 给出相同 IP，且与被测 IP 同属
		// IPv4 或 IPv6，才用于评估 IPAPI。跨地址族差异可能只是双栈出口不同。
		gptIP, gptFamily := normalizeAuditIP(result.OpenaiTraceIP)
		claudeIP, claudeFamily := normalizeAuditIP(result.ClaudeTraceIP)
		if ip != "" && gptIP != "" && gptIP == claudeIP &&
			gptFamily == ipFamily && claudeFamily == ipFamily {
			provider.addEvidence(ip, ip != gptIP, ip+" != "+gptIP)
		}
	}

	// GeoAPI：只有独立平台已形成严格多数时，才把 GeoAPI 与共识相反记为强冲突。
	seenGeoAttempts := make(map[string]struct{}, len(diag.GeoAPIAttempts))
	for _, attempt := range diag.GeoAPIAttempts {
		host := normalizeAuditSource(attempt)
		if host == "" {
			continue
		}
		if _, exists := seenGeoAttempts[host]; exists {
			continue
		}
		seenGeoAttempts[host] = struct{}{}
		if provider := a.ensureProvider(true, host); provider != nil {
			provider.attempts++
		}
	}
	geoSource := normalizeAuditSource(diag.GeoAPISource)
	if geoSource != "" {
		provider := a.ensureProvider(true, geoSource)
		if _, attempted := seenGeoAttempts[geoSource]; !attempted {
			provider.attempts++
		}
		provider.selected++
		if ip != "" {
			provider.uniqueIPs[ip] = struct{}{}
			geoCountry := strings.ToUpper(strings.TrimSpace(diag.GeoAPICountry))
			if isValidRegionCode(geoCountry) && isValidRegionCode(mediaRegion) {
				provider.addEvidence(ip, geoCountry != strings.ToUpper(mediaRegion),
					ip+" GeoAPI="+geoCountry+" media="+strings.ToUpper(mediaRegion))
			}
		}
	}
}

func assessAPIProvider(provider *apiProviderAudit, isSharedMeAPI bool) apiProviderAssessment {
	assessment := apiProviderAssessment{status: "insufficient-validation"}
	if provider == nil {
		return assessment
	}
	assessment.uniqueIPs = len(provider.uniqueIPs)
	for _, evidence := range provider.evidence {
		switch evidence {
		case apiAuditEvidenceMismatch:
			assessment.mismatchIPs++
		case apiAuditEvidenceMatch:
			assessment.matchedIPs++
		default:
			// 同一 IP 同时出现匹配和不匹配观察，视为不确定，不纳入比例。
		}
	}
	assessment.validatedIPs = assessment.mismatchIPs + assessment.matchedIPs
	if assessment.validatedIPs > 0 {
		assessment.mismatchRate = float64(assessment.mismatchIPs) / float64(assessment.validatedIPs)
	}

	if assessment.validatedIPs >= apiAuditMinEvidence &&
		assessment.mismatchIPs >= apiAuditMinEvidence &&
		assessment.mismatchRate >= apiAuditMinMismatchRate {
		assessment.status = "suspected-result-error"
	} else if provider.attempts >= apiAuditMinAttempts && provider.selected == 0 && !isSharedMeAPI {
		assessment.status = "repeated-attempts-no-success"
	} else if assessment.mismatchIPs > 0 {
		assessment.status = "observe-isolated-conflict"
	} else if isSharedMeAPI {
		assessment.status = "shared-me-api-not-selected-as-final-geoapi"
	} else if assessment.validatedIPs > 0 {
		assessment.status = "no-conflict-observed"
	}

	for sample := range provider.samples {
		assessment.sampleMismatches = append(assessment.sampleMismatches, sample)
	}
	sort.Strings(assessment.sampleMismatches)
	if len(assessment.sampleMismatches) > apiAuditSampleLimit {
		assessment.sampleMismatches = assessment.sampleMismatches[:apiAuditSampleLimit]
	}
	return assessment
}

func (a *apiSourceAudit) LogSummary() {
	if a == nil {
		return
	}
	a.mu.Lock()
	ipSnapshot := cloneAPIProviderMap(a.ipAPIs)
	geoSnapshot := cloneAPIProviderMap(a.geoAPIs)
	a.mu.Unlock()

	logAPIProviderSummary("IPAPI", ipSnapshot, false)
	logAPIProviderSummary("GeoAPI", geoSnapshot, true)
}

func cloneAPIProviderMap(source map[string]*apiProviderAudit) map[string]*apiProviderAudit {
	result := make(map[string]*apiProviderAudit, len(source))
	for host, provider := range source {
		copyProvider := &apiProviderAudit{
			attempts:  provider.attempts,
			selected:  provider.selected,
			uniqueIPs: make(map[string]struct{}, len(provider.uniqueIPs)),
			evidence:  make(map[string]uint8, len(provider.evidence)),
			samples:   make(map[string]struct{}, len(provider.samples)),
		}
		for ip := range provider.uniqueIPs {
			copyProvider.uniqueIPs[ip] = struct{}{}
		}
		for ip, evidence := range provider.evidence {
			copyProvider.evidence[ip] = evidence
		}
		for sample := range provider.samples {
			copyProvider.samples[sample] = struct{}{}
		}
		result[host] = copyProvider
	}
	return result
}

func logAPIProviderSummary(kind string, providers map[string]*apiProviderAudit, geo bool) {
	hosts := make([]string, 0, len(providers))
	for host := range providers {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	for _, host := range hosts {
		provider := providers[host]
		sharedMeAPI := geo && host == "ip.122911.xyz"
		assessment := assessAPIProvider(provider, sharedMeAPI)
		mismatchRate := fmt.Sprintf("%.0f%%", assessment.mismatchRate*100)
		selectionRate := "n/a"
		if provider.attempts > 0 {
			selectionRate = fmt.Sprintf("%.0f%%", float64(provider.selected)/float64(provider.attempts)*100)
		}
		attrs := []any{
			"api", host,
			"attempts", provider.attempts,
			"selected", provider.selected,
			"selection_rate", selectionRate,
			"unique_ips", assessment.uniqueIPs,
			"validated_ips", assessment.validatedIPs,
			"mismatch_ips", assessment.mismatchIPs,
			"matched_ips", assessment.matchedIPs,
			"mismatch_rate", mismatchRate,
			"status", assessment.status,
		}
		if sharedMeAPI {
			attrs = append(attrs, "role", "shared GeoAPI + MeAPI precheck endpoint")
		}
		if len(assessment.sampleMismatches) > 0 {
			attrs = append(attrs, "mismatch_samples", assessment.sampleMismatches)
		}

		if strings.ToLower(os.Getenv("MEDIA_UNLOCK_DEBUG")) != "" {
			switch assessment.status {
			case "suspected-result-error":
				if geo {
					slog.Warn("GeoAPI 多个独立 IP 的国家结果持续偏离平台严格多数，建议检查或移除该来源", attrs...)
				} else {
					slog.Warn("IPAPI 多个独立 IP 的出口地址持续偏离 GPT/Claude 双 Trace，疑似返回了错误出口 IP", attrs...)
				}
			case "repeated-attempts-no-success":
				slog.Warn(kind+" 多次被尝试但从未成为最终数据来源，疑似不可用或返回数据不合格", attrs...)
			case "observe-isolated-conflict":
				slog.Info(kind+" 出现少量可验证冲突，样本不足，暂不判定来源故障", attrs...)
			case "no-conflict-observed":
				slog.Info(kind+" 来源已验证样本暂未发现明显冲突", attrs...)
			default:
				slog.Info(kind+" 来源样本不足，暂不能判断数据质量", attrs...)
			}
		}
	}
}
