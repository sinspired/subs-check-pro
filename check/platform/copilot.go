package platform

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type copilotUser struct {
	ID         string `json:"id"`
	RegionCode string `json:"regionCode"`
}

// CopilotResult 保存 Copilot 的服务可用状态和 API 识别到的地区。
type CopilotResult struct {
	HomeOK bool
	APIOK  bool
	Region string // 仅在用户 API 返回有效 regionCode 时填写。
}

// CheckCopilot 保留原有接口，兼容已有调用方。
func CheckCopilot(httpClient *http.Client) (homeOK, apiOK bool, err error) {
	result, err := CheckCopilotDetailed(httpClient)
	return result.HomeOK, result.APIOK, err
}

// CheckCopilotDetailed 先验证用户接口；接口失败时以首页确认服务入口，不从首页推断地区。
func CheckCopilotDetailed(httpClient *http.Client) (CopilotResult, error) {
	if httpClient == nil {
		return CopilotResult{}, fmt.Errorf("Copilot: HTTP client is nil")
	}

	const ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	apiReq, err := http.NewRequest(http.MethodGet, "https://copilot.microsoft.com/c/api/user", nil)
	if err != nil {
		return CopilotResult{}, err
	}
	apiReq.Header.Set("User-Agent", ua)
	apiReq.Header.Set("Accept", "application/json")

	apiResp, err := httpClient.Do(apiReq)
	if err != nil {
		// API 子路径可能被代理出口单独拦截；以 Copilot 首页复核真实服务入口。
		homeOK, homeErr := checkCopilotHome(httpClient, ua)
		if homeErr != nil {
			return CopilotResult{}, fmt.Errorf("Copilot user API: %v; homepage fallback: %w", err, homeErr)
		}
		if homeOK {
			return CopilotResult{HomeOK: true}, nil
		}
		return CopilotResult{}, err
	}
	apiBody, readErr := io.ReadAll(io.LimitReader(apiResp.Body, 16*1024))
	apiResp.Body.Close()
	if readErr != nil {
		homeOK, homeErr := checkCopilotHome(httpClient, ua)
		if homeErr != nil {
			return CopilotResult{}, fmt.Errorf("Copilot user API response: %v; homepage fallback: %w", readErr, homeErr)
		}
		if homeOK {
			return CopilotResult{HomeOK: true}, nil
		}
		return CopilotResult{}, readErr
	}

	if apiResp.StatusCode >= 200 && apiResp.StatusCode < 300 {
		var user copilotUser
		if err := json.Unmarshal(apiBody, &user); err == nil && strings.TrimSpace(user.ID) != "" && validCountryCode(strings.ToUpper(strings.TrimSpace(user.RegionCode))) {
			return CopilotResult{HomeOK: true, APIOK: true, Region: strings.ToUpper(strings.TrimSpace(user.RegionCode))}, nil
		}
		// API 已返回页面，但结构无法识别时仍以首页确认实际服务入口。
		homeOK, homeErr := checkCopilotHome(httpClient, ua)
		if homeErr != nil {
			return CopilotResult{}, fmt.Errorf("Copilot user API response was unrecognized; homepage fallback: %w", homeErr)
		}
		if homeOK {
			return CopilotResult{HomeOK: true}, nil
		}
		return CopilotResult{}, fmt.Errorf("Copilot user API returned an invalid user response")
	}

	// API 的限流或上游临时错误不等于 Copilot 首页不可用；先验证真实入口。
	if apiResp.StatusCode == http.StatusTooManyRequests || apiResp.StatusCode == http.StatusRequestTimeout || apiResp.StatusCode >= 500 {
		homeOK, homeErr := checkCopilotHome(httpClient, ua)
		if homeErr != nil {
			return CopilotResult{}, fmt.Errorf("Copilot user API returned HTTP %d; homepage fallback: %w", apiResp.StatusCode, homeErr)
		}
		if homeOK {
			return CopilotResult{HomeOK: true}, nil
		}
		return CopilotResult{}, retryableHTTPError("Copilot user API", apiResp.StatusCode)
	}
	// 任意非成功 API 响应都只代表该 API 路径不可用；首页可以达成部分可用判定。
	homeOK, err := checkCopilotHome(httpClient, ua)
	if err != nil {
		return CopilotResult{}, err
	}
	return CopilotResult{HomeOK: homeOK}, nil
}

func checkCopilotHome(httpClient *http.Client, ua string) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, "https://copilot.microsoft.com/", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return false, retryableHTTPError("Copilotˀ", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || isCloudflareBlock(resp, body) {
		return false, nil
	}
	if resp.Request == nil || resp.Request.URL == nil || resp.Request.URL.Hostname() != "copilot.microsoft.com" {
		return false, nil
	}
	return true, nil
}

func isCloudflareBlock(resp *http.Response, body []byte) bool {
	lower := strings.ToLower(string(body))
	if resp != nil && strings.EqualFold(resp.Header.Get("CF-Mitigated"), "challenge") {
		return true
	}
	return strings.Contains(lower, "attention required! | cloudflare") ||
		strings.Contains(lower, "sorry, you have been blocked") ||
		strings.Contains(lower, "you are unable to access")
}

func validCountryCode(code string) bool {
	code = strings.TrimSpace(code)
	return len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z'
}
