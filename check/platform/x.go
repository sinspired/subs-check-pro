package platform

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CheckX 直接检查 X 首页，而不是仅凭 robots.txt 可读就认定用户能使用 X。
// x.com 当前经 Cloudflare 提供；twitter.com 也会回到同一站点/CDN，不能作为独立绕行入口。
// 若遇到 CDN 挑战、代理错误页或 IPv6 地址展示页，均不算正向证据。
func CheckX(httpClient *http.Client) (bool, error) {
	if httpClient == nil {
		return false, fmt.Errorf("X: HTTP client is nil")
	}
	const ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	req, err := http.NewRequest(http.MethodGet, "https://x.com/", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return false, retryableHTTPError("X homepage", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, nil
	}
	if resp.Request == nil || resp.Request.URL == nil {
		return false, nil
	}
	host := strings.ToLower(resp.Request.URL.Hostname())
	if host != "x.com" && host != "www.x.com" {
		return false, nil
	}

	// 只读取首页前 128 KiB，检查真实 X Web 应用特征。
	// 部分 IPv6/代理故障页会以 200 返回单个地址或纯文本，不能据此误标 X。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return false, err
	}
	if isCloudflareBlock(resp, body) || strings.EqualFold(resp.Header.Get("CF-Mitigated"), "challenge") {
		return false, nil
	}
	return looksLikeXHomepage(string(body)), nil
}

func looksLikeXHomepage(body string) bool {
	lower := strings.ToLower(body)
	if !strings.Contains(lower, "<html") {
		return false
	}
	markers := []string{
		// 当前 X Web 客户端使用 abs.twimg.com/x-web/... 的入口脚本。
		"abs.twimg.com/x-web/",
		// 兼容旧版 Web 客户端与首页 SSR 中的稳定标记。
		"twitter-site-verification",
		"api.x.com",
		"client-web",
		"log in to x",
		"data-testid=\"primarycolumn\"",
	}
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// CheckXCloudflareRegion 通过 X 自身的 Cloudflare Trace 获取服务端识别的出口地区。
// 只在 X 首页已确认可用、且其他 Cloudflare 服务没有提供一致地区时调用。
func CheckXCloudflareRegion(httpClient *http.Client) (string, error) {
	return getTraceRegion(httpClient, "https://x.com/cdn-cgi/trace")
}
