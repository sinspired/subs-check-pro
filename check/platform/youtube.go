package platform

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	// "INNERTUBE_CONTEXT_GL":"US"
	// "GL":"US"
	// reYoutubeGL 提取 INNERTUBE_CONTEXT_GL 国家码（大写 ISO 3166-1 alpha-2）
	reYoutubeGL          = regexp.MustCompile(`(?i)"INNERTUBE_CONTEXT_GL"\s*:\s*"([A-Z]{2})"`)
	reYoutubeCountry     = regexp.MustCompile(`(?i)"countryCode"\s*:\s*"([A-Z]{2})"`)
	reYoutubeGLShort     = regexp.MustCompile(`(?i)"gl"\s*:\s*"([A-Z]{2})"`)
	reYoutubeCountryHTML = regexp.MustCompile(`(?i)id=["']country-code["'][^>]*>\s*([A-Z]{2})\s*<`)
	reYoutubeGLCN        = regexp.MustCompile(`(?i)"gl"\s*:\s*"CN"`)
)

// youtubeCNSignals CN 封锁信号集，任意命中即判定为 CN
// www.google.cn  —— 送中跳转残留链接
// "gl":"CN"      —— JSON state 中的地区标记（小写 key，部分页面）
// youtube.com/unsupported_browser —— CN IP 常见落地页之一
var youtubeCNSignals = []*regexp.Regexp{
	regexp.MustCompile(`(?i)www\.google\.cn`),
	reYoutubeGLCN,
	regexp.MustCompile(`(?i)youtube\.com/unsupported_browser`),
}

// YouTubeResult 将地区识别与 Premium 页面判断分开，便于验证地区来源是否一致。
type YouTubeResult struct {
	Region           string
	Premium          bool
	Unsupported      bool // Premium 在当前地区不可用；不代表 YouTube 本身不可访问。
	CNMarked         bool // 页面/跳转命中 YouTube 的 CN 特征，但页面直接地区码可能被伪装。
	NeedPolicyLookup bool // Premium/地区需要核验且未命中 YouTube 专属 CN 标记时，使用 Google 匿名政策页确认真实出口地区。
}

// CheckYoutube 保留原有接口；ˣ 表示 YouTube 可访问但 Premium 在该地区不可用。
func CheckYoutube(httpClient *http.Client) (string, error) {
	result, err := CheckYoutubeDetailed(httpClient)
	if err != nil {
		return "", err
	}
	if result.CNMarked {
		return "CNˣ", nil
	}
	if result.Region == "CN" && result.Unsupported {
		// 中国大陆仍可访问 YouTube；Premium 不可用由 ˣ 表示，不影响 YouTube 正向访问标签。
		return "CNˣ", nil
	}
	if result.Unsupported {
		if result.Region == "" {
			return "ˣ", nil
		}
		return result.Region + "ˣ", nil
	}
	if result.Premium {
		return result.Region, nil
	}
	return "", nil
}

// CheckYoutubeDetailed 检测 YouTube Premium 页面，并独立返回 YouTube 自己识别的地区码。
func CheckYoutubeDetailed(httpClient *http.Client) (YouTubeResult, error) {
	var result YouTubeResult
	if httpClient == nil {
		return result, fmt.Errorf("YouTube: HTTP client is nil")
	}

	// 复制 client 以观察重定向，不修改调用方共享的 Client。
	// google.cn 与 /sorry/ 是用户确认过的 CN 隐形标记，命中后保留 301/302 响应供上层处理。
	localClient := *httpClient
	cnRedirect := false
	previousRedirect := localClient.CheckRedirect
	localClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if isYouTubeCNRedirect(req.URL) {
			cnRedirect = true
			return http.ErrUseLastResponse
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}

	req, err := http.NewRequest(http.MethodGet, "https://www.youtube.com/premium?hl=en", nil)
	if err != nil {
		return result, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")

	resp, err := localClient.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()

	isRedirect := resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound
	if cnRedirect || (isRedirect && isYouTubeCNRedirectLocation(resp.Header.Get("Location"))) {
		result.Region = "CN"
		result.Unsupported = true
		result.CNMarked = true
		result.NeedPolicyLookup = false // 已命中 YouTube 专属 CN 标记，无需再用政策页确认 YouTube 标签。
		return result, nil
	}

	finalHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalHost = strings.ToLower(resp.Request.URL.Hostname())
	}
	if finalHost == "google.cn" || strings.HasSuffix(finalHost, ".google.cn") {
		result.Region = "CN"
		result.Unsupported = true
		result.CNMarked = true
		result.NeedPolicyLookup = false // 已命中 YouTube 专属 CN 标记，无需再用政策页确认 YouTube 标签。
		return result, nil
	}
	if finalHost != "youtube.com" && finalHost != "www.youtube.com" && finalHost != "m.youtube.com" {
		return result, fmt.Errorf("YouTube redirected to unexpected host %q", finalHost)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnavailableForLegalReasons {
			result.Unsupported = true
			return result, nil
		}
		return result, retryableHTTPError("YouTube Premium", resp.StatusCode)
	}

	// 地区码和 Premium 标记位于页面初始化 HTML 中；限制读取量，避免异常大页面占用过多内存。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return result, err
	}
	lowerBody := bytes.ToLower(body)

	for _, re := range []*regexp.Regexp{
		reYoutubeGL,
		reYoutubeCountry,
		reYoutubeGLShort,
		reYoutubeCountryHTML,
	} {
		if match := re.FindSubmatch(body); len(match) > 1 {
			result.Region = strings.ToUpper(string(match[1]))
			break
		}
	}

	// “YouTube Premium”只是产品名称，可能出现在导航/介绍文案中，不能单独证明该地区可开通。
	// 仅使用更具体的服务能力标记，缺少标记时交由 Google 匿名政策页核对地区。
	result.Premium = bytes.Contains(lowerBody, []byte("ad-free")) ||
		bytes.Contains(lowerBody, []byte("spunlimited"))

	explicitPremiumUnavailable := bytes.Contains(lowerBody, []byte("premium is not available in your country")) ||
		bytes.Contains(lowerBody, []byte("premium is not available in your region"))
	// 只有识别到 YouTube 自身页面内容时，缺少 Premium 正向标记才视为 Premium 不可用。
	// 纯同意页/拦截页没有地区或页面初始化特征时仍保持 Unknown，避免误加 YT。
	hasYouTubePageEvidence := result.Region != "" ||
		bytes.Contains(lowerBody, []byte("ytcfg.set(")) ||
		bytes.Contains(lowerBody, []byte("ytinitialdata")) || explicitPremiumUnavailable
	if result.Region == "CN" || explicitPremiumUnavailable || (!result.Premium && hasYouTubePageEvidence) {
		result.Unsupported = true
	}

	// Premium 正向可用但页面未给出地区时，也需要政策页补齐地区。
	needsRegionFallback := result.Unsupported || (result.Premium && result.Region == "")
	// 仅在 Premium 未确认/明确不可用时扫描 CN 隐形标记，避免正常节点做无意义的额外分析。
	// 这些标记表示 YouTube 页面可能被特殊标记为 CN，不代表代理出口真实位置就是 CN。
	if needsRegionFallback && hasYouTubeCNSignal(body) {
		result.Region = "CN"
		result.Unsupported = true
		result.CNMarked = true
	}

	// YouTube 页面已确认可访问，但 Premium 不可用/未出现正向能力标记时，通过匿名 Google 政策页确认真实出口国家。
	// 命中 YouTube 专属 CN 标记时保留 YT-CNˣ，不为 YouTube 单独查询政策页；
	// 未命中时才请求政策页，并与 Gemini 的 /sorry/ 或 Google 地区冲突复核共享请求。
	result.NeedPolicyLookup = needsRegionFallback && !result.CNMarked
	return result, nil
}

func hasYouTubeCNSignal(body []byte) bool {
	for _, signal := range youtubeCNSignals {
		if signal.Match(body) {
			return true
		}
	}
	return false
}

func isYouTubeCNRedirect(target *url.URL) bool {
	if target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	path := strings.ToLower(target.EscapedPath())
	return host == "google.cn" || strings.HasSuffix(host, ".google.cn") ||
		strings.Contains(path, "/sorry/") ||
		((host == "youtube.com" || host == "www.youtube.com") && strings.Contains(path, "/unsupported_browser"))
}

func isYouTubeCNRedirectLocation(location string) bool {
	if strings.TrimSpace(location) == "" {
		return false
	}
	target, err := url.Parse(location)
	if err == nil && isYouTubeCNRedirect(target) {
		return true
	}
	lower := strings.ToLower(location)
	return strings.Contains(lower, "google.cn") || strings.Contains(lower, "/sorry/") ||
		strings.Contains(lower, "youtube.com/unsupported_browser") || strings.TrimSpace(lower) == "/unsupported_browser"
}
