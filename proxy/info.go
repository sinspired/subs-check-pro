package proxies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/sinspired/checkip/pkg/ipinfo"
	"github.com/sinspired/subs-check-pro/v3/config"
)

var ipAPIs = []string{
	// 可尝试在api后加 /cdn-cgi/trace, 如能返回loc则不可使用.
	"https://check.torproject.org/api/ip",
	// "https://qifu-api.baidubce.com/ip/local/geo/v1/district",
	// "https://r.inews.qq.com/api/ip2city",
	"https://g3.letv.com/r?format=1",
	"https://cdid.c-ctrip.com/model-poc2/h",
	"https://whois.pconline.com.cn/ipJson.jsp",
	"https://api.live.bilibili.com/xlive/web-room/v1/index/getIpInfo",
	// "https://6.ipw.cn/",
	"https://api6.ipify.org?format=json", // IPv4使用了 CFCDN, IPv6 位置准确
}

var geoAPIs = []string{
	"https://ip.122911.xyz/api/ipinfo",
	"https://ident.me/json",
	"https://tnedi.me/json",
	"https://api.seeip.org/geoip",
	"https://checkip.info/json",
}

var ipAPIsMe = []string{}
var geoAPIsMe = []string{"https://ip.122911.xyz/api/ipinfo"}

// NewIPInfoClient 创建 ipinfo 检测客户端.
func NewIPInfoClient(httpClient *http.Client, db *maxminddb.Reader, ipList, geoList []string) (*ipinfo.Client, error) {
	// 从当前项目 (subs-check-pro) 的全局配置中读取 ISP 设置
	c := config.GlobalConfig

	if c.ISPTimeout <= 0 {
		c.ISPTimeout = 5 // 默认 5 秒，最高 15 秒
	} else if c.ISPTimeout > 15 {
		c.ISPTimeout = 15 // 最大 15 秒
	}

	// 映射为 ipinfo 工具包所需的配置结构
	ispCfg := ipinfo.ISPConfig{
		ISPCheck:                 c.ISPCheck,
		ISPTimeout:               time.Duration(c.ISPTimeout) * time.Second,
		ISPCheckAPIKeyIPAPI:      c.ISPCheckAPIKeyIPAPI,
		ISPCheckAPIKeyProxyCheck: c.ISPCheckAPIKeyProxyCheck,
		ISPCheckAPIKeyIPLocate:   c.ISPCheckAPIKeyIPLocate,
		ISPCheckAPIKeyIPData:     c.ISPCheckAPIKeyIPData,
	}

	// 初始化客户端并注入配置
	opts := []ipinfo.Option{
		ipinfo.WithHTTPClient(httpClient),
		ipinfo.WithIPAPIs(ipList...),
		ipinfo.WithGeoAPIs(geoList...),
		ipinfo.WithISPConfig(ispCfg),
		// 原先通过进程级环境变量排除 CN，会在并发节点间互相覆盖；改为每个 Client 独立配置。
		ipinfo.WithExcludedCountryCodes("CN"),
	}
	if db != nil {
		opts = append(opts, ipinfo.WithDBReader(db))
	}
	// 外部 MaxMind Reader 不可用时，让 ipinfo 包尝试打开自身内置数据库；
	// 这样即使外层 DB 未加载，仍可继续执行 GeoAPI / ISP API Key 回退。
	return ipinfo.New(opts...)
}

// GetProxyCountry 获取代理节点的位置代码，使用 github.com/sinspired/checkip/pkg/ipinfo API 获取 Analyzed 结果：
//
// - BadCFNode: HK⁻¹
//
// - CFNodeWithSameCountry: HK¹⁺
//
// - CFNodeWithDifferentCountry: HK¹-US⁰
//
// - NodeWithoutCF: HK²
//
// - 前两位字母是实际浏览网站识别的位置, -US⁰为使用CF CDN服务的网站识别的位置, 比如GPT, X等
func GetProxyCountry(httpClient *http.Client, db *maxminddb.Reader, getAnalyzedCtx context.Context, cfLoc string, cfIP string) (loc, ip, countryCodeTag, ispTag string, err error) {
	loc, ip, countryCodeTag, ispTag, _, err = GetProxyCountryDetailed(httpClient, db, getAnalyzedCtx, cfLoc, cfIP)
	return
}

// GetProxyCountryDetailed 获取代理出口位置，并记录实际使用的 API 与解析阶段。
// 当 GeoIP/MaxMind 未能取得国家时，最后使用已配置 API Key 的 ISP 数据源补齐。
func GetProxyCountryDetailed(httpClient *http.Client, db *maxminddb.Reader, getAnalyzedCtx context.Context, cfLoc string, cfIP string) (loc, ip, countryCodeTag, ispTag string, diag ProxyCountryDiagnostics, err error) {
	diag.Attempted = true

	cliMe, meErr := NewIPInfoClient(httpClient, db, ipAPIsMe, geoAPIsMe)
	if meErr == nil && cliMe != nil {
		defer closeIPInfoClient(cliMe)
		retries := config.GlobalConfig.SubUrlsReTry
		if retries < 1 {
			retries = 1
		}
		for range retries {
			var analysis ipinfo.GeoIPDiagnostics
			loc, ip, countryCodeTag, ispTag, analysis, err = cliMe.GetAnalyzedDetailed(getAnalyzedCtx, cfLoc, cfIP)
			diag.merge(analysis)
			if loc != "" && countryCodeTag != "" && !shouldResolveLocalISP(countryCodeTag) {
				diag.Method = "me-geo-api"
				return loc, ip, countryCodeTag, ispTag, diag, nil
			}
		}
	} else {
		slog.Debug("创建 MeAPI IPInfo 客户端失败", "error", meErr)
	}

	cli, mainErr := NewIPInfoClient(httpClient, db, ipAPIs, geoAPIs)
	if mainErr == nil && cli != nil {
		defer closeIPInfoClient(cli)
		var analysis ipinfo.GeoIPDiagnostics
		loc, ip, countryCodeTag, ispTag, analysis, err = cli.GetAnalyzedDetailed(getAnalyzedCtx, cfLoc, cfIP)
		diag.merge(analysis)
		if loc != "" && countryCodeTag != "" && !shouldResolveLocalISP(countryCodeTag) {
			diag.Method = "ip-api+maxmind-or-geo-api"
			return loc, ip, countryCodeTag, ispTag, diag, nil
		}

		// GeoIP 未取得国家码，或只得到 Local ISP 占位结果时，利用已配置的 ISP API Key 进行最后一次独立查询。
		if ip == "" {
			ip = diag.IP
		}
		ispInfo, ispAttempts := cli.GetISPDetailDetailed(ip)
		diag.ISPAPIAttempts = appendUniqueHosts(diag.ISPAPIAttempts, ispAttempts...)
		if ispInfo != nil {
			if ispInfo.IP != "" && ip == "" {
				ip = ispInfo.IP
			}
			if ispInfo.Source != "" {
				diag.ISPSource = ispInfo.Source
				diag.CountrySource = "ISP API Key"
			}
			if ispInfo.CountryCode != "" {
				diag.ISPRegion = strings.ToUpper(strings.TrimSpace(ispInfo.CountryCode))
			}
			if ispInfo.Type != "" {
				diag.ISPType = string(ispInfo.Type)
			}

			if isCountryCode(diag.ISPRegion) {
				loc = diag.ISPRegion
				ipData := ipinfo.CreateIPDataFromIP(ip)
				ipData.CountryCode = loc
				isCF := false
				if ip != "" {
					isCF = cli.CheckCDN(ipData)
				}
				switch {
				case ip == "":
					countryCodeTag = loc // 只有国家码、没有公网 IP 时不伪造节点类型。
				case !isCF:
					countryCodeTag = loc + "²"
				case cfLoc != "":
					cfLoc = strings.ToUpper(strings.TrimSpace(cfLoc))
					if cfLoc == loc {
						countryCodeTag = loc + "¹⁺"
					} else {
						countryCodeTag = loc + "¹-" + cfLoc + "⁰"
					}
				default:
					// API Key 已给出真实 IP 国家且 IP 属于 CF 网段；不因 Trace 缺失直接判 BadCFNode。
					countryCodeTag = loc + "¹"
				}
				if ispInfo.Details != "" {
					ispTag = ispInfo.Format()
				}
				diag.Fallback = "ISP API Key"
				diag.Method = "isp-api-fallback"
				diag.IP = ip
				diag.IsCDN = isCF
				return loc, ip, countryCodeTag, ispTag, diag, nil
			}
		}
	} else {
		err = mainErr
	}

	// ISP Key 没有返回有效地区时，保留此前已有的 Local ISP 占位结果，不将其误改成空白。
	if countryCodeTag == "Local ISP" && loc != "" && !isCountryCode(diag.ISPRegion) {
		diag.Method = "local-isp-unresolved"
		if diag.IP == "" {
			diag.IP = ip
		}
		return loc, ip, countryCodeTag, ispTag, diag, nil
	}
	if loc == "" && diag.ISPRegion == "" && diag.GeoLookupStage == "" && meErr != nil {
		err = meErr
	}
	diag.Method = "unresolved"
	if diag.IP == "" {
		diag.IP = ip
	}
	return "", ip, "", ispTag, diag, err
}

// GetProxyCountryFromTraceIP 在普通 IP API/GeoAPI 未取得公网 IP 时，复用已验证可达的 GPT/Claude Cloudflare Trace IP。
// 该路径只做已知 IP 的 MaxMind 与 ISP API Key 查询，不再重复请求整组匿名 IP API。
func GetProxyCountryFromTraceIP(httpClient *http.Client, db *maxminddb.Reader, traceIP, cfLoc, traceSource string) (loc, ip, countryCodeTag, ispTag string, diag ProxyCountryDiagnostics, err error) {
	traceIP = strings.TrimSpace(traceIP)
	parsed := net.ParseIP(traceIP)
	if parsed == nil || !parsed.IsGlobalUnicast() || parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsLinkLocalUnicast() || parsed.IsUnspecified() {
		return "", "", "", "", diag, errors.New("Cloudflare Trace 未提供有效公网 IP")
	}
	ip = parsed.String()
	cfLoc = strings.ToUpper(strings.TrimSpace(cfLoc))
	diag.Attempted = true
	diag.Method = "cloudflare-trace-ip"
	diag.Fallback = "Cloudflare Trace IP"
	diag.IP = ip
	diag.CFTraceIP = ip
	diag.CFTraceRegion = cfLoc
	// Trace IP 是回退时复用的已知出口 IP，不是 IPAPI 端点；不写入 IPAPI 来源审计。
	_ = traceSource // 保留现有函数签名，兼容调用方。

	cli, clientErr := NewIPInfoClient(httpClient, db, nil, nil)
	if clientErr != nil {
		return "", ip, "", "", diag, fmt.Errorf("创建 Trace IP 查询客户端失败: %w", clientErr)
	}
	if cli == nil {
		return "", ip, "", "", diag, errors.New("创建 Trace IP 查询客户端失败: nil client")
	}
	defer closeIPInfoClient(cli)

	ipData := ipinfo.CreateIPDataFromIP(ip)
	if _, mmErr := cli.LookupGeoIPDataWithMMDB(ipData); mmErr == nil && isCountryCode(ipData.CountryCode) {
		diag.MMDBCountry = strings.ToUpper(ipData.CountryCode)
		diag.GeoLookupStage = "Cloudflare Trace IP -> MaxMind hit"
		if !strings.EqualFold(diag.MMDBCountry, "CN") {
			loc = diag.MMDBCountry
			diag.CountrySource = "MaxMind (Cloudflare Trace IP)"
		}
	} else {
		diag.GeoLookupStage = "Cloudflare Trace IP -> MaxMind miss"
	}
	diag.IsCDN = cli.CheckCDN(ipData)

	// ISP API Key 是最后补齐渠道。MaxMind 已有结果时仍记录 ISP 来源，供交叉诊断，
	// 但不会在此处直接覆盖 MaxMind；最终国家是否修正由媒体/ISP 独立来源共识决定。
	ispInfo, ispAttempts := cli.GetISPDetailDetailed(ip)
	diag.ISPAPIAttempts = appendUniqueHosts(diag.ISPAPIAttempts, ispAttempts...)
	if ispInfo != nil {
		diag.ISPSource = ispInfo.Source
		diag.ISPRegion = strings.ToUpper(strings.TrimSpace(ispInfo.CountryCode))
		if ispInfo.Type != "" {
			diag.ISPType = string(ispInfo.Type)
		}
		if ispInfo.Details != "" {
			ispTag = ispInfo.Format()
		}
	}
	if loc == "" && isCountryCode(diag.ISPRegion) {
		loc = diag.ISPRegion
		diag.CountrySource = "ISP API Key (Cloudflare Trace IP)"
		diag.Fallback = "ISP API Key via Cloudflare Trace IP"
	}
	if loc == "" {
		diag.Method = "cloudflare-trace-ip-unresolved"
		return "", ip, "", ispTag, diag, nil
	}

	switch {
	case !diag.IsCDN:
		countryCodeTag = loc + "²"
	case isCountryCode(cfLoc) && cfLoc == loc:
		countryCodeTag = loc + "¹⁺"
	case isCountryCode(cfLoc):
		countryCodeTag = loc + "¹-" + cfLoc + "⁰"
	default:
		countryCodeTag = loc + "¹"
	}
	return loc, ip, countryCodeTag, ispTag, diag, nil
}

// shouldResolveLocalISP 判断 Local ISP 占位结果是否还应继续调用已配置的 ISP API Key。
func shouldResolveLocalISP(countryTag string) bool {
	return strings.EqualFold(strings.TrimSpace(countryTag), "Local ISP") && hasConfiguredISPAPIKeys()
}

// hasConfiguredISPAPIKeys 检查是否启用了可提供国家码的 ISP API Key；不记录或返回密钥内容。
func hasConfiguredISPAPIKeys() bool {
	c := config.GlobalConfig
	return c.ISPCheck && (strings.TrimSpace(c.ISPCheckAPIKeyIPAPI) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyProxyCheck) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyIPLocate) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyIPData) != "")
}

func closeIPInfoClient(cli *ipinfo.Client) {
	if cli == nil {
		return
	}
	if err := cli.Close(); err != nil {
		slog.Warn("关闭 ipinfo 客户端失败", "err", err)
	}
}

func isCountryCode(code string) bool {
	code = strings.ToUpper(strings.TrimSpace(code))
	return len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z'
}
