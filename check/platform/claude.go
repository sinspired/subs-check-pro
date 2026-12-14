package platform

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// Anthropic Supported Regions Policy, effective 2026-11-12.
// 该清单用于判断置信度，不再作为唯一可用地区白名单。
const claudeSupportedRegionCodes = `AL DZ AD AO AG AR AM AU AT AZ BS BH BD BB BE BZ BJ BT BO BA BW BR BN BG BF BI CV KH CM CA CF TD CL CO KM CG CD CR CI HR CY CZ DK DJ DM DO EC EG SV GQ ER EE SZ ET FJ FI FR GA GM GE DE GH GR GD GT GN GW GY HT HN HU IS IN ID IQ IE IL IT JM JP JO KZ KE KI KW KG LA LV LB LS LR LY LI LT LU MG MW MY MV ML MT MH MR MU MX FM MD MC MN ME MA MZ NA NR NP NL NZ NI NE NG MK NO OM PK PW PS PA PG PY PE PH PL PT QA RO RW KN LC VC WS SM ST SA SN RS SC SL SG SK SI SO SB ZA KR SS ES LK SD SR SE CH TW TJ TZ TH TL TG TO TT TN TR TM TV UG UA AE GB US UY UZ VU VA VN ZM ZW PR AS GU MP VI`

// 明确封锁地区优先否决；其余有效两位地区码按“多半可用”处理。
// 不在官方支持清单内的非封锁地区仍给正向结果，但必须带 ˀ 推定角标。
const claudeBlockedRegionCodes = ` AF BY CN CU HK IR KP MO RU SY `

// CloudflareTraceInfo 是 Cloudflare trace 直接观察到的出口地区和公网 IP。
type CloudflareTraceInfo struct {
	Region            string
	IP                string
	RegionUnconfirmed bool // 地区未命中官方支持清单，仅基于未命中封锁名单作推定。
}

// CheckClaudeTrace 读取 Claude Cloudflare Trace。
// 返回值表示地区是否未命中明确封锁名单；官方清单外地区会通过 RegionUnconfirmed 标记推定状态。
// 这不是账号可用性保证，也不代表账号所在地或账号本身符合政策。
func CheckClaudeTrace(httpClient *http.Client) (bool, CloudflareTraceInfo, error) {
	trace, err := getTraceInfo(httpClient, "https://claude.ai/cdn-cgi/trace")
	if err != nil {
		return false, CloudflareTraceInfo{}, fmt.Errorf("Claude: %w", err)
	}
	available := isClaudeRegionAvailable(trace.Region)
	trace.RegionUnconfirmed = available && !isClaudeSupportedRegion(trace.Region)
	return available, trace, nil
}

// CheckClaude 保留原有接口，兼容现有调用方。
func CheckClaude(httpClient *http.Client) (bool, string, error) {
	available, trace, err := CheckClaudeTrace(httpClient)
	return available, trace.Region, err
}

func isClaudeRegionAvailable(region string) bool {
	region = normalizeClaudeRegion(region)
	return isAlpha2RegionCode(region) && !isClaudeBlockedRegion(region)
}

func isClaudeBlockedRegion(region string) bool {
	region = normalizeClaudeRegion(region)
	return isAlpha2RegionCode(region) && strings.Contains(claudeBlockedRegionCodes, " "+region+" ")
}

func isClaudeSupportedRegion(region string) bool {
	region = normalizeClaudeRegion(region)
	return isAlpha2RegionCode(region) && strings.Contains(" "+claudeSupportedRegionCodes+" ", " "+region+" ")
}

func normalizeClaudeRegion(region string) string {
	return strings.ToUpper(strings.TrimSpace(region))
}

func isAlpha2RegionCode(region string) bool {
	return len(region) == 2 && region[0] >= 'A' && region[0] <= 'Z' && region[1] >= 'A' && region[1] <= 'Z'
}

func getTraceRegion(httpClient *http.Client, endpoint string) (string, error) {
	trace, err := getTraceInfo(httpClient, endpoint)
	return trace.Region, err
}

func getTraceInfo(httpClient *http.Client, endpoint string) (CloudflareTraceInfo, error) {
	if httpClient == nil {
		return CloudflareTraceInfo{}, fmt.Errorf("HTTP client is nil")
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return CloudflareTraceInfo{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	resp, err := httpClient.Do(req)
	if err != nil {
		return CloudflareTraceInfo{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if err != nil {
		return CloudflareTraceInfo{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CloudflareTraceInfo{}, retryableHTTPError("Cloudflare trace", resp.StatusCode)
	}
	var trace CloudflareTraceInfo
	for _, line := range strings.Split(string(body), "\n") {
		if value, ok := strings.CutPrefix(line, "loc="); ok {
			value = strings.ToUpper(strings.TrimSpace(value))
			if isAlpha2RegionCode(value) {
				trace.Region = value
			}
		}
		if value, ok := strings.CutPrefix(line, "ip="); ok {
			value = strings.TrimSpace(value)
			if net.ParseIP(value) != nil {
				trace.IP = value
			}
		}
	}
	if trace.Region == "" {
		return trace, fmt.Errorf("trace response does not contain a valid loc")
	}
	return trace, nil
}
