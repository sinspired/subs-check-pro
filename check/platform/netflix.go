package platform

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const netflixLicensedTitleID = "81280792" // LEGO Ninjago：地区版权测试样本

var netflixUnavailableRE = regexp.MustCompile(`(?i)oh no!|this title (?:currently )?(?:isn['’]t|is not) available to watch in your country`)

// NetflixResult 区分全球授权基准和地区版权内容样本。
type NetflixResult struct {
	OriginalAvailable bool   // 保留字段兼容旧调用方；单样本检测不再额外请求全球授权影片
	RegionalCatalog   bool   // 地区版权测试影片可访问
	Region            string // 地区化标题 URL 中识别到的 ISO 国家码；未出现时为空。
}

// CheckNetflix 保留原有接口；true 表示地区版权测试影片可访问。
func CheckNetflix(httpClient *http.Client) (bool, error) {
	result, err := CheckNetflixDetailed(httpClient)
	if err != nil {
		return false, err
	}
	return result.RegionalCatalog, nil
}

// CheckNetflixDetailed 只检查一部地区版权样本，避免重复请求多部影片页面。
func CheckNetflixDetailed(httpClient *http.Client) (*NetflixResult, error) {
	result := &NetflixResult{}
	available, region, err := checkNetflixTitle(httpClient, netflixLicensedTitleID, "LEGO Ninjago")
	if err != nil {
		return result, err
	}
	result.RegionalCatalog = available
	result.Region = region
	return result, nil
}

// checkNetflixTitle 返回影片页面是否可访问；无法识别或请求失败时返回错误。
func checkNetflixTitle(httpClient *http.Client, id, title string) (bool, string, error) {
	if httpClient == nil {
		return false, "", fmt.Errorf("Netflix: HTTP client is nil")
	}

	endpoint := "https://www.netflix.com/title/" + id
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return false, "", err
	}

	// 明确的地区不可用正文优先于 HTTP 状态码；无地区拒绝标记的 403 仍是 Unknown，最终不加 NF。
	if netflixUnavailableRE.Match(body) {
		return false, "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", retryableHTTPError("Netflix title "+id, resp.StatusCode)
	}

	// 标题页应仍位于 Netflix 域名和对应的 /title/{id} 路径，并能在页面内容中识别影片名称。
	if resp.Request == nil || resp.Request.URL == nil {
		return false, "", fmt.Errorf("Netflix title %s response has no final URL", id)
	}
	finalURL := resp.Request.URL
	finalHost := strings.ToLower(finalURL.Hostname())
	if (finalHost != "netflix.com" && !strings.HasSuffix(finalHost, ".netflix.com")) ||
		!strings.Contains(finalURL.Path, "/title/"+id) {
		return false, "", fmt.Errorf("Netflix title %s redirected outside its title page", id)
	}
	if strings.Contains(strings.ToLower(string(body)), strings.ToLower(title)) {
		return true, netflixRegionFromURL(finalURL), nil
	}
	return false, "", fmt.Errorf("Netflix title %s response is not a recognizable title page", id)
}

func netflixRegionFromURL(finalURL *url.URL) string {
	if finalURL == nil {
		return ""
	}
	segments := strings.Split(strings.Trim(finalURL.Path, "/"), "/")
	for i := 1; i < len(segments); i++ {
		if segments[i] != "title" || i == 0 {
			continue
		}
		candidate := strings.ToUpper(strings.SplitN(segments[i-1], "-", 2)[0])
		if validCountryCode(candidate) {
			return candidate
		}
	}
	return ""
}
