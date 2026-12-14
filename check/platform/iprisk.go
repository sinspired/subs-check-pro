package platform

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/metacubex/mihomo/common/convert"
	"github.com/sinspired/subs-check-pro/v3/utils"
)

var reIPRiskAPIScore = regexp.MustCompile(`(?i)"score"\s*:\s*"?(\d{1,3})"?`)

// CheckIPRisk 优先使用已配置的 IPQualityScore、AbuseIPDB；均不可用时回退到 Scamalytics。
// API Key 是可选项，不配置时保持原有 Scamalytics 行为。
func CheckIPRisk(httpClient *http.Client, ip string, ipQualityScoreKey, abuseIPDBKey string) (string, error) {
	if strings.TrimSpace(ip) == "" {
		return "", fmt.Errorf("IP risk: IP address is empty")
	}

	var providerErrors []string
	if key := strings.TrimSpace(ipQualityScoreKey); key != "" {
		score, err := checkIPQualityScore(httpClient, ip, key)
		if err == nil {
			return score, nil
		}
		providerErrors = append(providerErrors, "IPQualityScore: "+err.Error())
	}
	if key := strings.TrimSpace(abuseIPDBKey); key != "" {
		score, err := checkAbuseIPDB(httpClient, ip, key)
		if err == nil {
			return score, nil
		}
		providerErrors = append(providerErrors, "AbuseIPDB: "+err.Error())
	}

	score, err := checkScamalytics(httpClient, ip)
	if err != nil && len(providerErrors) > 0 {
		return "", fmt.Errorf("IP risk providers failed (%s); Scamalytics fallback failed: %w", strings.Join(providerErrors, "; "), err)
	}
	return score, err
}

type ipQualityScoreResponse struct {
	Success    bool   `json:"success"`
	FraudScore *int   `json:"fraud_score"`
	Message    string `json:"message"`
}

func checkIPQualityScore(client *http.Client, ip, apiKey string) (string, error) {
	endpoint := "https://ipqualityscore.com/api/json/ip/" + url.PathEscape(apiKey) + "/" + url.PathEscape(ip)
	body, err := doIPRiskGet(client, endpoint, "")
	if err != nil {
		return "", err
	}
	var data ipQualityScoreResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("invalid JSON: %w", err)
	}
	if !data.Success {
		return "", fmt.Errorf("API rejected request: %s", strings.TrimSpace(data.Message))
	}
	if data.FraudScore == nil || *data.FraudScore < 0 || *data.FraudScore > 100 {
		return "", fmt.Errorf("missing or invalid fraud_score")
	}
	return strconv.Itoa(*data.FraudScore) + "%", nil
}

type abuseIPDBResponse struct {
	Data struct {
		AbuseConfidenceScore *int `json:"abuseConfidenceScore"`
	} `json:"data"`
}

func checkAbuseIPDB(client *http.Client, ip, apiKey string) (string, error) {
	endpoint := "https://api.abuseipdb.com/api/v2/check?ipAddress=" + url.QueryEscape(ip) + "&maxAgeInDays=90"
	body, err := doIPRiskGet(client, endpoint, apiKey)
	if err != nil {
		return "", err
	}
	var data abuseIPDBResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("invalid JSON: %w", err)
	}
	if data.Data.AbuseConfidenceScore == nil || *data.Data.AbuseConfidenceScore < 0 || *data.Data.AbuseConfidenceScore > 100 {
		return "", fmt.Errorf("missing or invalid abuseConfidenceScore")
	}
	return strconv.Itoa(*data.Data.AbuseConfidenceScore) + "%", nil
}

func doIPRiskGet(client *http.Client, endpoint, apiKey string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", convert.RandUserAgent())
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Key", apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, retryableHTTPError("IP risk", resp.StatusCode)
	}
	return body, nil
}

func checkScamalytics(client *http.Client, ip string) (string, error) {
	req, err := http.NewRequest("GET", utils.JoinURL("https://scamalytics.com/ip", ip), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", convert.RandUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", retryableHTTPError("IP risk", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil && err != io.EOF {
		return "", err
	}
	_, after, ok := strings.Cut(string(body), "IP Fraud Risk API")
	if !ok {
		return "", fmt.Errorf("IP risk page does not contain the Scamalytics risk API section")
	}
	match := reIPRiskAPIScore.FindStringSubmatch(after)
	if len(match) < 2 {
		return "", fmt.Errorf("IP risk API response does not contain a valid score")
	}
	score, err := strconv.Atoi(match[1])
	if err != nil || score < 0 || score > 100 {
		return "", fmt.Errorf("IP risk API returned an invalid score")
	}
	return strconv.Itoa(score) + "%", nil
}
