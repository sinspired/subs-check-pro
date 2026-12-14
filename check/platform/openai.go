package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

var cookieConsentRequiredFalse = regexp.MustCompile(`(?i)["']cookie_consent_required["']\s*:\s*false`)

// CheckOpenAI 检测OpenAI可用性
//
// 1.如果全部通过，ChatGPT客户端可正常使用，res.Openai = true，tag为"GPT⁺"
//
// 2.如果只通过cookies检测 或 client检测，res.OpenaiWeb = true，tag为"GPT"
//
// 经在Windows和ios客户端测试，如果仅通过一项检测，客户端很大概率不能使用，但web端很大概率可以使用。所以如果全部通过添加了一个角标"⁺",保留仅通过一项检测的tag为"GPT",web端用户几乎不需要发现标签变化。
func CheckOpenAI(httpClient *http.Client) (cookiesOK, clientOK bool, err error) {
	cookiesOK, cookiesErr := CheckCookies(httpClient)
	clientOK, clientErr := CheckClient(httpClient)

	// 两条入口独立验证：其中一条已有正向证据时，不应被另一条的限流/超时抹掉。
	if cookiesOK || clientOK {
		return cookiesOK, clientOK, nil
	}
	if cookiesErr != nil && clientErr != nil {
		return false, false, errors.Join(cookiesErr, clientErr)
	}
	if cookiesErr != nil {
		return false, false, cookiesErr
	}
	return false, false, clientErr
}

// CheckCookies 通过 OpenAI cookie requirements 接口判断地区限制。
func CheckCookies(httpClient *http.Client) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, "https://api.openai.com/compliance/cookie_requirements", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, err
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "unsupported_country") || resp.StatusCode == http.StatusUnavailableForLegalReasons {
		return false, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, retryableHTTPError("OpenAI cookie API", resp.StatusCode)
	}
	if len(body) == 0 {
		return false, fmt.Errorf("OpenAI cookie API returned an empty response")
	}
	return true, nil
}

// CheckClient 通过 iOS 客户端入口检测 OpenAI；根路径的明确 type=dc 响应为正向信号。
func CheckClient(httpClient *http.Client) (bool, error) {
	// 使用 iOS ChatGPT 客户端实际访问的根路径；server_status 接口另作诊断对照。
	req, err := http.NewRequest(http.MethodGet, "https://ios.chat.openai.com/", nil)
	if err != nil {
		return false, err
	}

	// 设置 移动设备 请求头
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_6_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/16G29 ChatGPT/3.0")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "com.openai.chatgpt")
	req.Header.Set("Referer", "https://chat.openai.com/")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Origin", "https://chat.openai.com")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("sec-ch-ua-mobile", "?1")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, err
	}

	// 根路径的这个 Cloudflare 响应是预期的正向信号：它表示请求到达了
	// iOS ChatGPT 入口并命中其 DC 拒绝响应，不应再因 HTTP 403 转去首页复核。
	var rootPayload struct {
		CFDetails string `json:"cf_details"`
		Type      string `json:"type"`
	}
	rootMarkerOK := false
	if json.Unmarshal(body, &rootPayload) == nil {
		details := strings.ToLower(strings.TrimSpace(rootPayload.CFDetails))
		rootMarkerOK = strings.EqualFold(strings.TrimSpace(rootPayload.Type), "dc") &&
			strings.Contains(details, "request is not allowed. please try again later.")
	}
	if rootMarkerOK {
		return true, nil
	}

	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "unsupported_country") ||
		strings.Contains(lower, "you may be connected to a disallowed isp") ||
		strings.Contains(lower, "sorry, you have been blocked") {
		return false, nil
	}
	if resp.StatusCode == http.StatusUnavailableForLegalReasons {
		return false, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		// 只有未识别的 403 才保留首页复核；明确的 type=dc 正向信号已在上面直接通过。
		return probeChatGPTHome(httpClient)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, retryableHTTPError("OpenAI iOS endpoint", resp.StatusCode)
	}
	return false, fmt.Errorf("OpenAI iOS root returned an unrecognized response (HTTP %d)", resp.StatusCode)
}

// checkOpenAIServerStatus 读取公开的移动端状态接口，仅用于诊断对照，不参与 GPT⁺ 结果计算。
func checkOpenAIServerStatus(httpClient *http.Client) (bool, error) {
	const endpoint = "https://ios.chat.openai.com/public-api/mobile/server_status/v1"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_6_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/16G29 ChatGPT/3.0")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, err
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnavailableForLegalReasons {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, retryableHTTPError("OpenAI iOS server_status", resp.StatusCode)
	}

	var payload struct {
		Status string `json:"status"`
		Error  struct {
			ErrorType string `json:"error_type"`
			Message   string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, fmt.Errorf("OpenAI iOS server_status returned invalid JSON: %w", err)
	}
	unsupported := strings.EqualFold(payload.Error.ErrorType, "unsupported_country") || strings.Contains(strings.ToLower(string(body)), "unsupported_country")
	if strings.EqualFold(strings.TrimSpace(payload.Status), "normal") {
		return true, nil
	}
	if unsupported {
		return false, nil
	}
	return false, fmt.Errorf("OpenAI iOS server_status returned an unrecognized status %q", payload.Status)
}

func probeChatGPTHome(httpClient *http.Client) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, "https://chatgpt.com/", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return false, err
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300 && cookieConsentRequiredFalse.Match(body)
	return ok, nil
}

// CheckOpenAITrace 通过 iOS ChatGPT 入口自身的 Cloudflare Trace 获取出口地区和公网 IP，避免额外访问 chatgpt.com。
// 调用方只应在 OpenAI 至少一个入口已有正向结果后调用，避免无效额外请求。
func CheckOpenAITrace(httpClient *http.Client) (CloudflareTraceInfo, error) {
	return getTraceInfo(httpClient, "https://chatgpt.com/cdn-cgi/trace")
}

// CheckOpenAIRegion 保留原有接口，兼容只需要地区码的调用方。
func CheckOpenAIRegion(httpClient *http.Client) (string, error) {
	trace, err := CheckOpenAITrace(httpClient)
	return trace.Region, err
}
