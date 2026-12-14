package platform

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

var reTikTokRegion = regexp.MustCompile(`(?i)"region"\s*:\s*"([A-Z]{2})"`)

func CheckTikTok(httpClient *http.Client) (string, error) {
	if httpClient == nil {
		return "", fmt.Errorf("TikTok: HTTP client is nil")
	}

	req, err := http.NewRequest(http.MethodGet, "https://www.tiktok.com/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	bodyLimit := int64(128 * 1024)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyLimit = 16 * 1024
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit))
	if err != nil {
		return "", err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnavailableForLegalReasons {
			return "", nil
		}
		if resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("TikTok homepage returned HTTP 403 without a region verdict")
		}
		return "", retryableHTTPError("TikTok homepage", resp.StatusCode)
	}
	match := reTikTokRegion.FindSubmatch(body)
	if len(match) < 2 {
		return "", nil
	}
	return strings.ToUpper(string(match[1])), nil
}
