package platform

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

var (
	diagnosticResponses sync.Map
	diagnosticSecretRE  = regexp.MustCompile(`(?i)("(?:access_token|refresh_token|id_token|authorization|cookie|set-cookie|csrf_token|session_token|api_key|aA8Wmf|GruApd|assertion|refreshToken|subject_token|device_token|client_secret|token)"\s*:\s*")[^"]*(")`)
	diagnosticOpaqueRE  = regexp.MustCompile(`(?i)("(?:TSDtV|GruApd)"\s*:\s*")(?:(?:\\.)|[^"\\])*(")`)
	diagnosticAPIKeyRE  = regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`)
	diagnosticBearerRE  = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._-]+`)
)

// logPageResponse 每个平台、请求路径、HTTP 状态和响应类别只输出一次，避免并发节点刷屏。
// 大页面仅输出前 32 KiB；YouTube Premium 首个样本完整输出，其余小型响应完整输出。
func logPageResponse(service, requestURL string, resp *http.Response, body []byte) {
	if resp == nil {
		return
	}

	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = diagnosticURL(resp.Request.URL.String())
	}
	requestURL = diagnosticURL(requestURL)

	path := requestURL
	if parsed, err := url.Parse(requestURL); err == nil {
		path = parsed.Host + parsed.EscapedPath()
	}
	class := diagnosticResponseClass(resp, body)
	key := service + "|" + path + "|" + resp.Status + "|" + class
	if _, loaded := diagnosticResponses.LoadOrStore(key, struct{}{}); loaded {
		return
	}

	maxLogBody := 32 * 1024
	if service == "YouTube Premium" {
		// YouTube Premium 是本轮地区识别的重点；只完整记录第一个页面样本，避免每个节点重复输出。
		maxLogBody = len(body)
	}
	preview := body
	truncated := false
	if len(preview) > maxLogBody {
		preview = preview[:maxLogBody]
		truncated = true
	}
	bodyText := strings.ToValidUTF8(string(preview), "�")
	bodyText = diagnosticSecretRE.ReplaceAllString(bodyText, `${1}[REDACTED]${2}`)
	bodyText = diagnosticOpaqueRE.ReplaceAllString(bodyText, `${1}[REDACTED]${2}`)
	bodyText = diagnosticAPIKeyRE.ReplaceAllString(bodyText, "[REDACTED_API_KEY]")
	bodyText = diagnosticBearerRE.ReplaceAllString(bodyText, `${1}[REDACTED]`)

	slog.Info("平台首次响应样本",
		"平台", service,
		"请求地址", requestURL,
		"最终地址", finalURL,
		"状态码", resp.StatusCode,
		"Content-Type", resp.Header.Get("Content-Type"),
		"Content-Length", resp.ContentLength,
		"Server", resp.Header.Get("Server"),
		"CF-Mitigated", resp.Header.Get("CF-Mitigated"),
		"Location", diagnosticURL(resp.Header.Get("Location")),
		"实际读取字节数", len(body),
		"日志正文是否截断", truncated,
		"响应正文", bodyText,
	)
}

func diagnosticResponseClass(resp *http.Response, body []byte) string {
	lower := bytes.ToLower(body)
	switch {
	case strings.EqualFold(resp.Header.Get("CF-Mitigated"), "challenge"),
		bytes.Contains(lower, []byte("cf-chl-")),
		bytes.Contains(lower, []byte("/sorry/index")),
		bytes.Contains(lower, []byte("just a moment")):
		return "challenge"
	case bytes.Contains(lower, []byte("unsupported_country")),
		bytes.Contains(lower, []byte("not available in your country")),
		bytes.Contains(lower, []byte("not available in your region")),
		bytes.Contains(lower, []byte("oh no!")):
		return "restricted"
	case bytes.Contains(lower, []byte("request is not allowed. please try again later.")):
		return "403-positive-marker"
	case bytes.Contains(lower, []byte("before you continue")):
		return "consent"
	default:
		return "normal"
	}
}

func diagnosticURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	for key := range q {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "token") || strings.Contains(lower, "code") ||
			strings.Contains(lower, "session") || strings.Contains(lower, "auth") ||
			strings.Contains(lower, "cookie") || strings.Contains(lower, "q") {
			q.Set(key, "[REDACTED]")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}
