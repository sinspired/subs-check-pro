package platform

import (
	"context"
	"net/http"
)

func CheckGoogle(httpClient *http.Client, ctx context.Context) (bool, error) {
	success, err := checkGoogleEndpoint(httpClient, ctx, "https://gstatic.com/generate_204", http.StatusNoContent)
	if err != nil || !success {
		return false, err
	}
	return checkGoogleEndpoint(httpClient, ctx, "https://www.google.com/generate_204", http.StatusNoContent)
}

func CheckGstatic(httpClient *http.Client, ctx context.Context) (bool, error) {
	return checkGoogleEndpoint(httpClient, ctx, "https://gstatic.com/generate_204", http.StatusNoContent)
}

// checkGoogleEndpoint 使用 HEAD 方法检查 URL 的状态码。
func checkGoogleEndpoint(httpClient *http.Client, ctx context.Context, endpoint string, statusCode int) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return false, err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.5")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	return resp.StatusCode == statusCode, nil
}
