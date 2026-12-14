package platform

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

const museURL = "https://muse.ai"

var museAntiBotMarkers = []string{
	"sorry, something went wrong",
	"static.facebook.com/images/logos",
}

var museRegionDeniedMarkers = []string{
	"not available in your country",
	"not available in your region",
	"unsupported_country",
}

// CheckMuseAI 返回 Yes、No、Risky 或空状态及错误。
// Muse 的 AYM 浏览器验证不能通过普通 HTTP 客户端完成。
func CheckMuseAI(httpClient *http.Client) (status, region string, err error) {
	if httpClient == nil {
		return "", "", fmt.Errorf("Muse AI: HTTP client is nil")
	}

	req, err := http.NewRequest(http.MethodGet, museURL, nil)
	if err != nil {
		return "", region, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", region, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", region, err
	}

	lowerBody := strings.ToLower(string(body))
	for _, marker := range museRegionDeniedMarkers {
		if strings.Contains(lowerBody, marker) {
			return "No", region, nil
		}
	}
	if resp.StatusCode == http.StatusUnavailableForLegalReasons {
		return "No", region, nil
	}
	// 没有明确地区拒绝正文的 403 只是请求失败，必须保留为 Unknown。
	if resp.StatusCode == http.StatusForbidden {
		return "", region, fmt.Errorf("Muse AI returned HTTP 403 without an explicit regional denial")
	}

	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Hostname() == "auth.muse.ai" {
		return "Risky", region, nil
	}
	for _, marker := range museAntiBotMarkers {
		if strings.Contains(lowerBody, marker) {
			return "Risky", region, nil
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return "Yes", region, nil
	}
	return "", region, retryableHTTPError("Muse AI", resp.StatusCode)
}
