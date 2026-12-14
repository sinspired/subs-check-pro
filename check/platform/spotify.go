package platform

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const spotifyURL = "https://www.spotify.com/api/content/v1/country-selector?platform=web&format=json"
const spotifyPlayerURL = "https://open.spotify.com/"

// CheckSpotify 优先读取 Spotify 地区接口；接口失效或被边缘节点拦截时，回退验证实际 Web Player 首页。
// 首页可访问只证明该代理能进入 Spotify Web Player，不额外声称账号订阅或播放权限。
func CheckSpotify(httpClient *http.Client) (bool, string, error) {
	if httpClient == nil {
		return false, "", fmt.Errorf("Spotify: HTTP client is nil")
	}

	req, err := http.NewRequest(http.MethodGet, spotifyURL, nil)
	if err != nil {
		return false, "", err
	}
	setSpotifyHeaders(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return checkSpotifyHome(httpClient, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	resp.Body.Close()
	if readErr != nil {
		return checkSpotifyHome(httpClient, readErr)
	}

	if isSpotifyRegionDenied(resp.StatusCode, body) {
		return false, "", nil
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return checkSpotifyHome(httpClient, retryableHTTPError("Spotify country selector", resp.StatusCode))
	}

	// 只有可解析的 JSON countryCode 才能作为地区接口成功；不能从 HTML 错误页的 /hk-zh/ 路径推断解锁。
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var payload struct {
			CountryCode string `json:"countryCode"`
		}
		if json.Unmarshal(body, &payload) == nil && validCountryCode(strings.ToUpper(strings.TrimSpace(payload.CountryCode))) {
			return true, strings.ToUpper(strings.TrimSpace(payload.CountryCode)), nil
		}
	}

	// 地区接口返回 HTML/404 或一般性 403 时，直接检查播放器入口；首页失败则不添加 SP。
	return checkSpotifyHome(httpClient, fmt.Errorf("Spotify country selector returned an unrecognized response (HTTP %d)", resp.StatusCode))
}

func checkSpotifyHome(httpClient *http.Client, cause error) (bool, string, error) {
	req, err := http.NewRequest(http.MethodGet, spotifyPlayerURL, nil)
	if err != nil {
		return false, "", err
	}
	setSpotifyHeaders(req)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := httpClient.Do(req)
	if err != nil {
		if cause != nil {
			return false, "", fmt.Errorf("Spotify country selector: %v; Web Player: %w", cause, err)
		}
		return false, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return false, "", err
	}

	finalHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalHost = strings.ToLower(resp.Request.URL.Hostname())
	}
	if isSpotifyRegionDenied(resp.StatusCode, body) {
		return false, "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", retryableHTTPError("Spotify Web Player", resp.StatusCode)
	}
	if finalHost != "open.spotify.com" || isCloudflareBlock(resp, body) || !strings.Contains(strings.ToLower(string(body)), "spotify") {
		return false, "", fmt.Errorf("Spotify Web Player returned an unrecognized page")
	}
	return true, spotifyRegionFromURL(resp.Request.URL), nil
}

func setSpotifyHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
}

func isSpotifyRegionDenied(status int, body []byte) bool {
	if status == http.StatusUnavailableForLegalReasons {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "not available in your country") ||
		strings.Contains(lower, "not available in your region") ||
		strings.Contains(lower, "unsupported_country")
}

func spotifyRegionFromURL(finalURL *url.URL) string {
	if finalURL == nil {
		return ""
	}
	segments := strings.Split(strings.Trim(finalURL.Path, "/"), "/")
	if len(segments) == 0 || segments[0] == "" || segments[0] == "api" {
		return ""
	}
	region := strings.ToUpper(strings.SplitN(segments[0], "-", 2)[0])
	if len(region) != 2 || region[0] < 'A' || region[0] > 'Z' || region[1] < 'A' || region[1] > 'Z' {
		return ""
	}
	return region
}
