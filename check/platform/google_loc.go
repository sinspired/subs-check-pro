package platform

import (
	"fmt"
	"io"
	"net/http"
	"regexp"

	"github.com/biter777/countries"
)

// Vcenbf 是 policies.google.com 匿名页面中的出口国家代码（ISO 3166-1 alpha-2）。
// NeedFIX:
var rePoliciesCountryCode = regexp.MustCompile(`"Vcenbf"\s*:\s*"([A-Z]{2})"`)

// "AA2YrTuNTDrifqkzeklsGQ5JsORPIYYHBQ","",2,1,200,"USA",null,null,"269","545"
// [1,null,null,40400,545,"USA",

// 兼容旧版政策页中的 alpha-3 国家代码。
var rePoliciesCountry = regexp.MustCompile(`\d,\d,200,"([A-Z]{3})"`)

// GetGoogleCountry 获取 Google 对匿名请求识别的出口国家。
// 仅在 YouTube 地区/Premium 信号需要核验、Gemini 触发 /sorry/ 或 Google 组内部地区冲突时调用。
// 始终禁用 Cookie Jar，避免账号/会话地区污染匿名出口判断。
func GetGoogleCountry(client *http.Client) (string, error) {
	if client == nil {
		return "", fmt.Errorf("Google country: HTTP client is nil")
	}
	anonymousClient := *client
	anonymousClient.Jar = nil

	req, err := http.NewRequest(http.MethodGet, "https://policies.google.com/terms?hl=en-US", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := anonymousClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", retryableHTTPError("Google country", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return "", err
	}
	if match := rePoliciesCountryCode.FindSubmatch(body); len(match) > 1 {
		return string(match[1]), nil
	}
	match := rePoliciesCountry.FindSubmatch(body)
	if len(match) < 2 {
		return "", nil
	}
	country := countries.ByName(string(match[1]))
	if country == countries.Unknown {
		return string(match[1]), nil
	}
	return country.Alpha2(), nil
}
