package platform

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/goccy/go-json"
)

const (
	disneyDeviceURL = "https://disney.api.edge.bamgrid.com/devices"
	disneyTokenURL  = "https://disney.api.edge.bamgrid.com/token"
	disneyGraphURL  = "https://disney.api.edge.bamgrid.com/graph/v1/device/graphql"

	disneyAuthHeader = "Bearer ZGlzbmV5JmJyb3dzZXImMS4wLjA.Cu56AgSfBTDag5NiRA81oLHkDZfu5L3CKadnefEAY84"
	disneyUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/123.0.0.0 Safari/537.36"

	disneyAPIResponseLimit int64 = 64 * 1024
)

// DisneyResult 表示 Disney+ 地区检测结果。
type DisneyResult struct {
	Unlocked    bool   // 当前地区受支持
	Unsupported bool   // 当前地区暂不受支持
	Banned      bool   // 请求被 Disney+ 明确拒绝
	Region      string // Disney+ 识别的地区代码
}

// CheckDisney 保留原有接口，兼容现有调用方。
func CheckDisney(httpClient *http.Client) (bool, error) {
	result, err := CheckDisneyDetailed(httpClient)
	if err != nil {
		return false, err
	}
	return result.Unlocked, nil
}

// CheckDisneyDetailed 使用匿名设备认证和 GraphQL 检查 Disney+ 地区支持状态。
func CheckDisneyDetailed(httpClient *http.Client) (*DisneyResult, error) {
	result := &DisneyResult{}
	if httpClient == nil {
		return result, fmt.Errorf("Disney+: HTTP client is nil")
	}

	// 第一步：注册匿名设备，获取 assertion。
	status, body, err := disneyDoRequest(
		httpClient,
		http.MethodPost,
		disneyDeviceURL,
		strings.NewReader(`{"deviceFamily":"browser","applicationRuntime":"chrome","deviceProfile":"windows","attributes":{}}`),
		"application/json",
		true,
	)
	if disneyIsBanned(status, body) {
		result.Banned = true
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("Disney+ devices request: %w", err)
	}
	if status < 200 || status >= 300 {
		return result, retryableHTTPError("Disney+ devices API", status)
	}

	var deviceData struct {
		Assertion string `json:"assertion"`
	}
	if err := json.Unmarshal(body, &deviceData); err != nil {
		return result, fmt.Errorf("Disney+: decode assertion response: %w", err)
	}
	if deviceData.Assertion == "" {
		return result, fmt.Errorf("Disney+: assertion token is missing")
	}

	// 第二步：使用 assertion 换取 refresh_token。
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:token-exchange")
	form.Set("latitude", "0")
	form.Set("longitude", "0")
	form.Set("platform", "browser")
	form.Set("subject_token", deviceData.Assertion)
	form.Set("subject_token_type", "urn:bamtech:params:oauth:token-type:device")

	status, body, err = disneyDoRequest(
		httpClient,
		http.MethodPost,
		disneyTokenURL,
		strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded",
		true,
	)
	if disneyIsBanned(status, body) {
		result.Banned = true
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("Disney+ token request: %w", err)
	}
	if status < 200 || status >= 300 {
		return result, retryableHTTPError("Disney+ token API", status)
	}

	var tokenData struct {
		RefreshToken     string `json:"refresh_token"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &tokenData); err != nil {
		return result, fmt.Errorf("Disney+: decode token response: %w", err)
	}
	if strings.EqualFold(tokenData.ErrorDescription, "forbidden-location") {
		result.Banned = true
		return result, nil
	}
	if tokenData.RefreshToken == "" {
		return result, fmt.Errorf("Disney+: refresh token is missing")
	}

	// 第三步：查询服务端识别的地区及是否受支持。
	graphqlPayload := struct {
		Query     string `json:"query"`
		Variables struct {
			Input struct {
				RefreshToken string `json:"refreshToken"`
			} `json:"input"`
		} `json:"variables"`
	}{
		Query: `mutation refreshToken($input: RefreshTokenInput!) {
			refreshToken(refreshToken: $input) {
				activeSession { sessionId }
			}
		}`,
	}
	graphqlPayload.Variables.Input.RefreshToken = tokenData.RefreshToken

	graphqlBody, err := json.Marshal(graphqlPayload)
	if err != nil {
		return result, fmt.Errorf("Disney+: encode GraphQL request: %w", err)
	}

	status, body, err = disneyDoRequest(
		httpClient,
		http.MethodPost,
		disneyGraphURL,
		bytes.NewReader(graphqlBody),
		"application/json",
		true,
	)
	if disneyIsBanned(status, body) {
		result.Banned = true
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("Disney+ GraphQL request: %w", err)
	}
	if status < 200 || status >= 300 {
		return result, retryableHTTPError("Disney+ GraphQL API", status)
	}

	var graphData struct {
		Extensions struct {
			SDK struct {
				Session struct {
					InSupportedLocation *bool `json:"inSupportedLocation"`
					Location            struct {
						CountryCode string `json:"countryCode"`
					} `json:"location"`
				} `json:"session"`
			} `json:"sdk"`
		} `json:"extensions"`
	}
	if err := json.Unmarshal(body, &graphData); err != nil {
		return result, fmt.Errorf("Disney+: decode GraphQL response: %w", err)
	}

	session := graphData.Extensions.SDK.Session
	result.Region = strings.ToUpper(strings.TrimSpace(session.Location.CountryCode))
	if len(result.Region) != 2 || session.InSupportedLocation == nil {
		return result, fmt.Errorf("Disney+: GraphQL response is missing region support data")
	}

	// Disney+ 对 JP 的 inSupportedLocation 判断存在特殊情况。
	if result.Region == "JP" {
		result.Unlocked = true
		return result, nil
	}

	result.Unlocked = *session.InSupportedLocation
	result.Unsupported = !result.Unlocked
	return result, nil
}

func disneyDoRequest(
	httpClient *http.Client,
	method string,
	endpoint string,
	body io.Reader,
	contentType string,
	withAuth bool,
) (int, []byte, error) {
	req, err := http.NewRequest(method, endpoint, body)
	if err != nil {
		return 0, nil, err
	}

	req.Header.Set("User-Agent", disneyUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if withAuth {
		req.Header.Set("Authorization", disneyAuthHeader)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, disneyAPIResponseLimit+1))
	if err != nil {
		return resp.StatusCode, responseBody, err
	}
	if int64(len(responseBody)) > disneyAPIResponseLimit {
		return resp.StatusCode, nil, fmt.Errorf("response body exceeds %d bytes", disneyAPIResponseLimit)
	}
	return resp.StatusCode, responseBody, nil
}

func disneyIsBanned(status int, body []byte) bool {
	// HTTP 451 是明确的法律/地区不可用状态；普通 403 可能只是边缘节点或代理拦截。
	if status == http.StatusUnavailableForLegalReasons {
		return true
	}
	body = bytes.ToLower(body)
	for _, marker := range [][]byte{
		[]byte("forbidden-location"),
		[]byte("unsupported_country"),
		[]byte("not available in your country"),
		[]byte("not available in your region"),
	} {
		if bytes.Contains(body, marker) {
			return true
		}
	}
	return false
}
