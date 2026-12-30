package check

import (
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sinspired/subs-check-pro/v3/check/platform"
	"github.com/sinspired/subs-check-pro/v3/config"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
	"github.com/sinspired/subs-check-pro/v3/save/method"
	"github.com/sinspired/subs-check-pro/v3/utils"
)

var (
	// CF 节点 (不一致): 匹配 US⁰
	reCFInconsistent = regexp.MustCompile(`(?:^|[^A-Z])([A-Z]{2})\x{2070}`)

	// CF 节点 (一致/Relay): 匹配 HK¹, SG⁺, HK¹⁺
	reCFConsistent = regexp.MustCompile(`(?:^|[^A-Z])([A-Z]{2})[\x{00B9}\x{00B3}\x{2074}-\x{2079}\x{207A}]+`)

	// CF 节点 (被墙/受限): 匹配 HK⁻¹
	reCFBlock = regexp.MustCompile(`(?:^|[^A-Z])([A-Z]{2})\x{207B}\x{00B9}`)

	// 非 CF 节点 (独立 VPS): 匹配 HK²
	reNonCF = regexp.MustCompile(`(?:^|[^A-Z])([A-Z]{2})\x{00B2}`)

	// 通用国旗匹配: 匹配 🇺🇸, 🇯🇵 等
	reFlag = regexp.MustCompile(`[\x{1F1E6}-\x{1F1FF}]{2}`)
)

// LastCheckResultStr 用于给 GUI 状态栏展示
var LastCheckResultStr atomic.Value

// AnalysisStats 统计结构
type AnalysisStats struct {
	Total      int
	Types      map[string]int
	Countries  map[string]int
	CFIncon    map[string]int // ⁰ (不一致)
	CFCon      map[string]int // ¹⁺ (一致)
	CFBlock    map[string]int // ⁻¹ (proxyIP 异常)
	NonCF      map[string]int // ² (独立VPS)
	Media      map[string]int // 已确认的媒体/AI 正向结果
	IPRisk     map[string]int // IP 风险评分分布，按原始百分比统计
	SpeedSum   int            // 速度总和
	SpeedCount int            // 参与测速数量
}

func newAnalysisStats() *AnalysisStats {
	return &AnalysisStats{
		Types:     make(map[string]int),
		Countries: make(map[string]int),
		CFIncon:   make(map[string]int),
		CFCon:     make(map[string]int),
		CFBlock:   make(map[string]int),
		NonCF:     make(map[string]int),
		Media:     make(map[string]int),
		IPRisk:    make(map[string]int),
	}
}

// GenerateAnalysisReport 生成节点质量分析报告
func (pc *ProxyChecker) GenerateAnalysisReport() {
	// 统计可用节点数量
	for _, result := range pc.results {
		if result.Proxy != nil {
			if subURL, ok := result.Proxy["sub_url"].(string); ok {
				proxyutils.SubStatsMutex.Lock() // 加锁
				stats := proxyutils.SubStats[subURL]
				stats.Success++
				proxyutils.SubStats[subURL] = stats
				proxyutils.SubStatsMutex.Unlock() // 解锁
			}
		}
	}

	globalAnalysis := newAnalysisStats()
	subAnalysis := make(map[string]*AnalysisStats)

	for _, result := range pc.results {
		if result.Proxy == nil {
			continue
		}

		subURL, _ := result.Proxy["sub_url"].(string)
		pType, _ := result.Proxy["type"].(string)
		name, _ := result.Proxy["name"].(string)
		detectedMedia := collectPlatformResultTags(result)
		ipRiskScore := strings.TrimSpace(result.IPRisk)
		hasIPRiskScore := reSegIPRiskTag.MatchString(ipRiskScore)

		update := func(s *AnalysisStats) {
			s.Total++
			s.Types[pType]++

			// 如果有速度则累计平均速度
			if speedON && result.Speed > 0 {
				s.SpeedSum += result.Speed
				s.SpeedCount++
			}

			// 节点属性识别
			hasTag := false
			// 由于增加了前缀匹配，submatch 的 index 1 才是真正的国家代码
			if m := reCFInconsistent.FindStringSubmatch(name); len(m) > 1 {
				s.CFIncon[m[1]]++
				s.Countries[m[1]]++
				hasTag = true
			}
			if m := reCFConsistent.FindStringSubmatch(name); len(m) > 1 {
				s.CFCon[m[1]]++
				s.Countries[m[1]]++
				hasTag = true
			}
			if m := reCFBlock.FindStringSubmatch(name); len(m) > 1 {
				s.CFBlock[m[1]]++
				s.Countries[m[1]]++
				hasTag = true
			}
			if m := reNonCF.FindStringSubmatch(name); len(m) > 1 {
				s.NonCF[m[1]]++
				s.Countries[m[1]]++
				hasTag = true
			}

			// 如果没有上角标，从国旗 Emoji 提取
			if !hasTag {
				if flags := reFlag.FindAllString(name, -1); len(flags) > 0 {
					for _, f := range flags {
						code := flagToCode(f)
						if code != "" {
							s.Countries[code]++
						}
					}
				}
			}

			// 只统计结构化检测结果中的正向字段，避免节点原名中的 GPT、X、NF 等普通文本
			// 被误计为解锁结果；部分可达结果单独记录，不冒充完整可用。
			for mediaName := range detectedMedia {
				s.Media[mediaName]++
			}
			if hasIPRiskScore {
				s.IPRisk[ipRiskScore]++
			}
		}

		update(globalAnalysis)
		if subURL != "" {
			if _, ok := subAnalysis[subURL]; !ok {
				subAnalysis[subURL] = newAnalysisStats()
			}
			update(subAnalysis[subURL])
		}
	}

	// 排序
	// sortedURLs := make([]string, 0, len(subAnalysis))
	// for u := range subAnalysis {
	// 	sortedURLs = append(sortedURLs, u)
	// }

	// 从 SubStats 获取所有订阅 URL，包含成功率为 0 的订阅
	sortedURLs := make([]string, 0, len(proxyutils.SubStats))
	for u := range proxyutils.SubStats {
		sortedURLs = append(sortedURLs, u)
	}
	slices.SortFunc(sortedURLs, func(a, b string) int {
		statA, statB := proxyutils.SubStats[a], proxyutils.SubStats[b]
		rateA := float64(statA.Success) / float64(max(1, statA.Total))
		rateB := float64(statB.Success) / float64(max(1, statB.Total))
		return cmpFloat(rateB, rateA)
	})

	// 并保存订阅成功率统计并打印成功率过低日志
	checkSubsSuccessRate(subAnalysis, sortedURLs)
	// 保存深度分析报告
	saveDetailedAnalysis(globalAnalysis, subAnalysis, sortedURLs)

	// 终端输出总结
	logSummary(globalAnalysis)

	// 获取最终处理的节点总数 (直接复用上面报告里计算 checkCount 的逻辑)
	checkCount := Progress.Load()
	if config.GlobalConfig.ProgressMode == "stage" || ForceClose.Load() || Successlimited.Load() {
		checkCount = AliveCount.Load()
	}

	// 组装要在 GUI 菜单栏展示的一行内容
	// 例如："上次检测: 15:38 | 可用: 100/300 | 耗时: 1分30秒 | 消耗:  "
	guiLine := fmt.Sprintf("%s丨%s丨%s · %d/%d",
		time.Now().Format("15:04"), // 只显示 时:分 比较紧凑
		prettyDuration(CheckDuration),
		CheckTrafficTotal,
		globalAnalysis.Total, // 成功可用的节点数
		int(checkCount),      // 检测的总节点数
	)

	// 存入全局变量供 GUI 读取
	LastCheckResultStr.Store(guiLine)
}

// saveDetailedAnalysis 输出包含总结和可视化数据的报告
func saveDetailedAnalysis(global *AnalysisStats, subs map[string]*AnalysisStats, sortedURLs []string) {
	var sb strings.Builder
	sb.WriteString("# 检测结果分析报告\n")
	sb.WriteString("# 生成时间: ")
	sb.WriteString(time.Now().Format(time.DateTime))
	sb.WriteString("\n\n")

	// 1. 总结性文案 (用于快速预览)
	sb.WriteString("summary: |\n")
	summary := generateSummary(global)
	sb.WriteString("  ")
	sb.WriteString(summary)
	sb.WriteString("\n\n")

	checkCount := Progress.Load()
	if config.GlobalConfig.ProgressMode == "stage" || ForceClose.Load() || Successlimited.Load() {
		checkCount = AliveCount.Load()
	}

	sb.WriteString("check_info:\n")
	sb.WriteString("  check_time: ")
	sb.WriteString(prettyTime(CheckStartTime))
	sb.WriteString("\n")
	sb.WriteString("  check_time_raw: ")
	sb.WriteString(CheckStartTime.Format(time.RFC3339))
	sb.WriteString("\n")
	sb.WriteString("  check_end_time_raw: ")
	sb.WriteString(CheckEndTime.Format(time.RFC3339))
	sb.WriteString("\n")
	sb.WriteString("  check_duration: ")
	sb.WriteString(prettyDuration(CheckDuration))
	sb.WriteString("\n")
	sb.WriteString("  check_duration_raw: ")
	sb.WriteString(strconv.FormatInt(int64(CheckDuration.Seconds()), 10))
	sb.WriteString("\n")
	sb.WriteString("  check_count: ")
	sb.WriteString(prettyTotal(int(checkCount)))
	sb.WriteString("\n")
	sb.WriteString("  check_count_raw: ")
	sb.WriteString(strconv.Itoa(int(checkCount)))
	sb.WriteString("\n")
	sb.WriteString("  check_traffic_total: ")
	sb.WriteString(CheckTrafficTotal)
	sb.WriteString("\n")
	sb.WriteString("  check_traffic_total_raw: ")
	sb.WriteString(strconv.FormatUint(TotalBytes.Load(), 10))
	sb.WriteString("\n")
	sb.WriteString("  check_traffic_upload_raw: ")
	sb.WriteString(strconv.FormatUint(UP.Load(), 10))
	sb.WriteString("\n")
	sb.WriteString("  check_traffic_download_raw: ")
	sb.WriteString(strconv.FormatUint(DOWN.Load(), 10))
	sb.WriteString("\n")
	// 计算本次检测所有订阅文件的大小
	var totalSubSize uint64
	for _, stat := range proxyutils.SubStats {
		totalSubSize += uint64(stat.Size)
	}
	sb.WriteString("  total_subs_size: ")
	sb.WriteString(utils.FormatTraffic(totalSubSize))
	sb.WriteString("\n")
	sb.WriteString("  total_subs_size_raw: ")
	sb.WriteString(strconv.FormatUint(totalSubSize, 10))
	sb.WriteString("\n")

	var speedText string
	if speedON {
		speedText = strconv.Itoa(config.GlobalConfig.MinSpeed)
	} else {
		speedText = "0"
	}
	sb.WriteString("  check_min_speed: ")
	sb.WriteString(speedText)
	sb.WriteString("\n")
	sb.WriteString("  check_success_limit: ")
	sb.WriteString(strconv.FormatInt(int64(config.GlobalConfig.SuccessLimit), 10))
	sb.WriteString("\n")
	sb.WriteString("  media_check_enabled: ")
	sb.WriteString(strconv.FormatBool(mediaON))
	sb.WriteString("\n")
	sb.WriteString("\n")

	// 本次启用的检测目标。统计分布只记录实际取得正向证据的节点。
	writeConfiguredPlatforms(&sb, config.GlobalConfig.Platforms)

	// 2. 全局统计 (可视化友好结构)
	sb.WriteString("global_analysis:\n")
	sb.WriteString("  alive_count: ")
	sb.WriteString(strconv.Itoa(global.Total))
	sb.WriteString("\n")
	sb.WriteString("  geography_distribution:")
	sb.WriteString(formatMap(global.Countries, "    "))
	sb.WriteString("\n")
	sb.WriteString("  protocol_distribution:")
	sb.WriteString(formatMap(global.Types, "    "))
	sb.WriteString("\n")

	writePlatformResultStats(&sb, global, "  ")

	sb.WriteString("  quality_metrics:\n")
	ratio := float64(getSum(global.CFCon)) / float64(max(1, global.Total)) * 100
	sb.WriteString("    cf_consistent_ratio: ")
	sb.WriteString(strconv.FormatFloat(ratio, 'f', 1, 64))
	sb.WriteString("%\n")

	sb.WriteString("    cf_details:\n")
	sb.WriteString("      consistent_¹⁺:")
	sb.WriteString(formatMap(global.CFCon, "        "))
	sb.WriteString("\n")
	sb.WriteString("      inconsistent_⁰:")
	sb.WriteString(formatMap(global.CFIncon, "        "))
	sb.WriteString("\n")
	sb.WriteString("      blocked_⁻¹:")
	sb.WriteString(formatMap(global.CFBlock, "        "))
	sb.WriteString("\n")
	sb.WriteString("    vps_details_²:")
	sb.WriteString(formatMap(global.NonCF, "      "))
	sb.WriteString("\n")

	// 3. 订阅排行与明细
	sb.WriteString("\nsubs_ranking:\n")

	var sbBad strings.Builder
	sbBad.WriteString("\nsubs_ranking_bad:\n")
	for _, u := range sortedURLs {
		st := subs[u] // 可能是 nil
		pStat := proxyutils.SubStats[u]
		rate := float64(pStat.Success) / float64(max(1, pStat.Total))

		if st != nil {
			sb.WriteString("  - url: ")
			sb.WriteString(u)
			sb.WriteString("\n")
			sb.WriteString("    stats: { rate: ")
			sb.WriteString(strconv.FormatFloat(rate*100, 'f', 4, 64))
			sb.WriteString("%, success: ")
			sb.WriteString(strconv.Itoa(pStat.Success))
			sb.WriteString(", total: ")
			sb.WriteString(strconv.Itoa(pStat.Total))
			sb.WriteString(" }\n")
			// 输出平均速度
			if speedON && st.SpeedCount > 0 {
				avgSpeed := st.SpeedSum / st.SpeedCount
				sb.WriteString("    avg_speed: ")
				if avgSpeed < 100 {
					sb.WriteString(strconv.Itoa(avgSpeed))
					sb.WriteString(" KB/s\n")
				} else {
					sb.WriteString(strconv.FormatFloat(float64(avgSpeed)/1024, 'f', 1, 64))
					sb.WriteString(" MB/s\n")
				}
			}
			// 输出流量
			if pStat.Traffic > 0 {
				sb.WriteString("    traffic: ")
				sb.WriteString(utils.FormatTraffic(pStat.Traffic))
				sb.WriteString("\n")
			}
			// 输出该订阅文件的大小
			if pStat.Size > 0 {
				sb.WriteString("    file_size: ")
				sb.WriteString(utils.FormatTraffic(uint64(pStat.Size)))
				sb.WriteString("\n")
			}
			sb.WriteString("    protocols: { ")
			sb.WriteString(formatMapToInline(st.Types))
			sb.WriteString(" }\n")
			sb.WriteString("    locations: { ")
			sb.WriteString(formatMapToInline(st.Countries))
			sb.WriteString(" }\n")
			sb.WriteString("    top_locations: [")
			sb.WriteString(getTopKeys(st.Countries, 3))
			sb.WriteString("]\n")
			writePlatformResultStats(&sb, st, "    ")
		} else {
			sbBad.WriteString("  - url: ")
			sbBad.WriteString(u)
			sbBad.WriteString("\n")
			sbBad.WriteString("    stats: { rate: ")
			sbBad.WriteString(strconv.FormatFloat(rate*100, 'f', 4, 64))
			sbBad.WriteString("%, success: ")
			sbBad.WriteString(strconv.Itoa(pStat.Success))
			sbBad.WriteString(", total: ")
			sbBad.WriteString(strconv.Itoa(pStat.Total))
			sbBad.WriteString(" }\n")
			// 输出消耗的流量
			if pStat.Traffic > 0 {
				sbBad.WriteString("    traffic: ")
				sbBad.WriteString(utils.FormatTraffic(pStat.Traffic))
				sbBad.WriteString("\n")
			}
			// 输出该订阅文件的大小
			if pStat.Size > 0 {
				sbBad.WriteString("    file_size: ")
				sbBad.WriteString(utils.FormatTraffic(uint64(pStat.Size)))
				sbBad.WriteString("\n")
			}
			// 写入明确的失效原因
			if pStat.ErrMsg != "" {
				sbBad.WriteString("    error: \"")
				sbBad.WriteString(pStat.ErrMsg)
				sbBad.WriteString("\"\n")
			}
		}
	}

	// 4. 远程订阅清单：每个清单拉取到的订阅链接及其归属关系。
	// 链接自身的统计（成功率/协议/地区/错误原因）已在上方 subs_ranking / subs_ranking_bad 中，
	// 前端按 URL 关联后展示在对应的远程订阅下方，这里不重复存一份。
	sbRemote := buildRemoteSubsYAML(proxyutils.SnapshotRemoteStats())

	_ = method.SaveToStats([]byte(sb.String()+sbBad.String()+sbRemote), "subs-analysis.yaml", "分析结果")
}

// buildRemoteSubsYAML 生成 remote_subs 段，结构示例：
//
//	remote_subs:
//	  - url: "https://example.com/list.txt"
//	    count: 12
//	    error: "..."        # 仅在清单拉取失败/解析不到链接时出现
//	    urls:
//	      - "https://a.example.com/sub"
//
// 字符串统一使用 strconv.Quote 输出双引号标量：其转义序列均为合法的 YAML 双引号转义，
// 可避免 URL 中的 # {} : 等字符被 YAML 误解析。
func buildRemoteSubsYAML(remotes []proxyutils.RemoteStat) string {
	if len(remotes) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("\nremote_subs:\n")
	for _, r := range remotes {
		sb.WriteString("  - url: ")
		sb.WriteString(strconv.Quote(r.URL))
		sb.WriteString("\n    count: ")
		sb.WriteString(strconv.Itoa(r.Count))
		sb.WriteString("\n")
		if r.ErrMsg != "" {
			sb.WriteString("    error: ")
			sb.WriteString(strconv.Quote(r.ErrMsg))
			sb.WriteString("\n")
		}
		if len(r.URLs) == 0 {
			sb.WriteString("    urls: []\n")
			continue
		}
		sb.WriteString("    urls:\n")
		for _, u := range r.URLs {
			sb.WriteString("      - ")
			sb.WriteString(strconv.Quote(u))
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// collectPlatformResultTags 从结构化检测结果统计正向服务标记，不解析节点显示名称。
// YouTube 页面正向可访问即计入；Premium/广告投放受限不等于 YouTube 服务不可访问。
func collectPlatformResultTags(result Result) map[string]struct{} {
	tags := make(map[string]struct{})
	// 对外统计仅区分 GPT+（完整客户端可用）与 GPT（仅网页/单入口可用），
	// 不再额外输出含义重叠的 OpenAI 汇总项。
	if result.Openai {
		tags["GPT+"] = struct{}{}
	} else if result.OpenaiWeb {
		tags["GPT"] = struct{}{}
	}
	switch result.Gemini.Access {
	case platform.AccessNormal:
		tags["Gemini"] = struct{}{}
	case platform.AccessRegionOnly:
		tags["Geminiˀ"] = struct{}{}
	}
	if result.Copilot && result.CopilotAPI {
		tags["Copilot"] = struct{}{}
	} else if result.Copilot {
		tags["Copilotˀ"] = struct{}{}
	}
	if result.Claude {
		if result.ClaudeRegionUnconfirmed {
			tags["Claudeˀ"] = struct{}{}
		} else {
			tags["Claude"] = struct{}{}
		}
	}
	if result.Netflix {
		tags["Netflix"] = struct{}{}
	}
	if result.Disney {
		tags["Disney+"] = struct{}{}
	}
	if result.Youtube != "" {
		tags["YouTube"] = struct{}{}
	}
	if result.TikTok != "" {
		tags["TikTok"] = struct{}{}
	}
	if result.X {
		tags["X"] = struct{}{}
	}
	if result.Spotify {
		tags["Spotify"] = struct{}{}
	}
	if result.MuseStatus == "Yes" {
		tags["Muse AI"] = struct{}{}
	}
	return tags
}

var mediaReportOrder = []string{
	"GPT+", "GPT", "Gemini", "Geminiˀ", "Copilot", "Copilotˀ", "Claude", "Claudeˀ",
	"Netflix", "Disney+", "YouTube", "TikTok", "X", "Spotify", "Muse AI",
}

// writeConfiguredPlatforms 输出本次启用的全部检测目标，使用 YAML 安全的双引号标量。
func writeConfiguredPlatforms(sb *strings.Builder, platforms []string) {
	if len(platforms) == 0 {
		sb.WriteString("configured_platforms: []\n\n")
		return
	}
	sb.WriteString("configured_platforms:\n")
	for _, plat := range platforms {
		sb.WriteString("  - ")
		sb.WriteString(strconv.Quote(plat))
		sb.WriteString("\n")
	}
	sb.WriteString("\n")
}

// writePlatformResultStats 写出平台正向结果数，以及独立的 IP 风险评分统计。
func writePlatformResultStats(sb *strings.Builder, stats *AnalysisStats, indent string) {
	sb.WriteString(indent);sb.WriteString("platform_results:\n")
	for _, name := range mediaReportOrder {
		sb.WriteString(indent);sb.WriteString("  ")
		sb.WriteString(strconv.Quote(name))
		sb.WriteString(": ")
		sb.WriteString(strconv.Itoa(stats.Media[name]))
		sb.WriteString("\n")
	}
	sb.WriteString(indent);sb.WriteString("ip_risk:\n")
	sb.WriteString(indent);sb.WriteString("  scored_count: ")
	sb.WriteString(strconv.Itoa(getSum(stats.IPRisk)))
	sb.WriteString("\n")
	sb.WriteString(indent);sb.WriteString("  score_distribution:")
	sb.WriteString(formatMap(stats.IPRisk, indent+"    "))
	sb.WriteString("\n")
}

// generateSummary 生成单段落详细摘要
func generateSummary(s *AnalysisStats) string {
	if s.Total == 0 {
		return "未探测到有效节点数据，请检查订阅源。"
	}

	// 1. 基础统计
	topCountry := getTopKeys(s.Countries, 1)
	cfConCount := getSum(s.CFCon)
	cfRatio := float64(cfConCount) / float64(max(1, s.Total)) * 100
	vpsCount := getSum(s.NonCF)
	vpsRatio := float64(vpsCount) / float64(max(1, s.Total)) * 100

	// 2. 线路特征描述
	lineFeature := "线路分布多样"
	if cfRatio > 70 {
		lineFeature = "以 Cloudflare 中转代理为主"
	} else if vpsRatio > 50 {
		lineFeature = "以 VPS 为主"
	}

	// 3. 分类获取流媒体和 AI 的前几名
	topMedia := getTopFiltered(s.Media, []string{"Netflix", "YouTube", "Disney+", "TikTok", "Spotify", "X", "Muse AI"}, 7)
	topAI := getTopFiltered(s.Media, []string{"GPT", "GPT+", "Gemini", "Geminiˀ", "Copilot", "Copilotˀ", "Claude", "Claudeˀ"}, 5)
	ipRiskCount := getSum(s.IPRisk)

	var speedText string
	if speedON {
		speedText = "，设置速度下限 " + strconv.Itoa(config.GlobalConfig.MinSpeed) + " KB/s"
	} else {
		speedText = "，未开启下载测速"
	}

	return "用时 " + prettyDuration(CheckDuration) +
		",消耗流量 " + CheckTrafficTotal +
		", 检测到 " + prettyTotal(s.Total) + " 个可用节点" + speedText + "。" +
		"覆盖 " + strconv.Itoa(len(s.Countries)) + " 个国家/地区 [Top: " + topCountry + "]; " +
		lineFeature + " [CF 中转 " + strconv.FormatFloat(cfRatio, 'f', 1, 64) +
		"%, VPS " + strconv.FormatFloat(vpsRatio, 'f', 1, 64) + "%]; " +
		"流媒体/社交解锁: [" + topMedia + "]; AI 解锁[" + topAI + "]; " +
		"IP 风险评分: " + strconv.Itoa(ipRiskCount) + " 个; " +
		"代理协议: " + getTopKeys(s.Types, 10) + "。"
}

// logSummary 终端结构化输出
func logSummary(s *AnalysisStats) {
	if s.Total == 0 {
		slog.Warn("分析完成：未发现有效节点")
		return
	}

	cfRatio := float64(getSum(s.CFCon)) / float64(max(1, s.Total)) * 100
	vpsRatio := float64(getSum(s.NonCF)) / float64(max(1, s.Total)) * 100

	slog.Info("检测摘要",
		"耗时", prettyDuration(CheckDuration),
		"CF", strconv.FormatFloat(cfRatio, 'f', 0, 64)+"%",
		"VPS", strconv.FormatFloat(vpsRatio, 'f', 0, 64)+"%",
		"协议", getTopKeys(s.Types, 10),
	)
}

// 工具函数
func prettyTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("01-02 15:04") // 月-日 时:分
}

func prettyDuration(d time.Duration) string {
	sec := int(d.Seconds())
	switch {
	case sec >= 3600:
		// 超过 60 分钟只显示分钟
		return strconv.Itoa(sec/60) + "分"
	case sec >= 60:
		return strconv.Itoa(sec/60) + "分 " + strconv.Itoa(sec%60) + "秒"
	default:
		return strconv.Itoa(sec) + "秒"
	}
}

func prettyTotal(n int) string {
	switch {
	case n >= 1000000:
		return strconv.Itoa(n/10000) + "万"
	case n >= 10000:
		return strconv.FormatFloat(float64(n)/10000.0, 'f', 1, 64) + "万"
	default:
		return strconv.Itoa(n)
	}
}

// getTopFiltered 根据白名单过滤并返回前 N 个统计项
func getTopFiltered(m map[string]int, filter []string, limit int) string {
	type kv struct {
		K string
		V int
	}
	var filtered []kv
	filterMap := make(map[string]bool)
	for _, f := range filter {
		filterMap[f] = true
	}

	for k, v := range m {
		if filterMap[k] && v > 0 {
			filtered = append(filtered, kv{k, v})
		}
	}

	slices.SortFunc(filtered, func(a, b kv) int { return b.V - a.V })

	var parts []string
	for i := 0; i < len(filtered) && i < limit; i++ {
		parts = append(parts,
			filtered[i].K+":"+strconv.Itoa(filtered[i].V),
		)
	}

	if len(parts) == 0 {
		return "无"
	}
	return strings.Join(parts, ", ")
}

func formatMap(m map[string]int, indent string) string {
	if len(m) == 0 {
		return " {}"
	}
	type kv struct {
		K string
		V int
	}
	var res []kv
	for k, v := range m {
		res = append(res, kv{k, v})
	}
	slices.SortFunc(res, func(a, b kv) int { return b.V - a.V })
	var out strings.Builder
	out.WriteString("\n")
	for _, item := range res {
		fmt.Fprintf(&out, "%s%s: %d\n", indent, item.K, item.V)
	}
	return strings.TrimRight(out.String(), "\n")
}

// formatMapToInline 将 map 转换为内联字符串: "ss: 10, trojan: 5"
func formatMapToInline(m map[string]int) string {
	if len(m) == 0 {
		return ""
	}
	type kv struct {
		K string
		V int
	}
	var res []kv
	for k, v := range m {
		res = append(res, kv{k, v})
	}
	// 按数量降序排列
	slices.SortFunc(res, func(a, b kv) int { return b.V - a.V })

	var parts []string
	for _, item := range res {
		parts = append(parts, item.K+": "+strconv.Itoa(item.V))
	}

	return strings.Join(parts, ", ")
}

func getTopKeys(m map[string]int, limit int) string {
	if len(m) == 0 {
		return ""
	}
	type kv struct {
		K string
		V int
	}
	var res []kv
	for k, v := range m {
		res = append(res, kv{k, v})
	}
	slices.SortFunc(res, func(a, b kv) int { return b.V - a.V })
	var keys []string
	for i := 0; i < len(res) && i < limit; i++ {
		keys = append(keys, res[i].K)
	}
	return strings.Join(keys, "|")
}

func getSum(m map[string]int) int {
	s := 0
	for _, v := range m {
		s += v
	}
	return s
}

// checkSubsSuccessRate 将成功率筛选与协议统计整合输出
func checkSubsSuccessRate(subs map[string]*AnalysisStats, sortedURLs []string) {
	threshold := config.GlobalConfig.SuccessRate
	var goodPart, lowPart, zeroPart strings.Builder

	// 1. 遍历并分类
	for _, u := range sortedURLs {
		st := subs[u]
		pStat := proxyutils.SubStats[u]

		rate := 0.0
		if pStat.Total > 0 {
			rate = float64(pStat.Success) / float64(pStat.Total)
		}

		// 构造协议字符串
		protoStr := ""
		if st != nil && len(st.Types) > 0 {
			type kv struct {
				k string
				v int
			}
			var protos []kv
			for k, v := range st.Types {
				protos = append(protos, kv{k, v})
			}
			slices.SortFunc(protos, func(a, b kv) int { return b.v - a.v })

			var protoParts []string
			for _, p := range protos {
				protoParts = append(protoParts, p.k+": "+strconv.Itoa(p.v))

			}
			protoStr = "[" + strings.Join(protoParts, "; ") + "]"
		}

		// 格式化行：- URL # 46.667% (7/15) ; vless: 8
		line := "  - " + u + " # " + strconv.FormatFloat(rate*100, 'f', 4, 64) + "% (" + strconv.Itoa(pStat.Success) + "/" + strconv.Itoa(pStat.Total) + ")" + protoStr + "\n"

		// 分类逻辑
		switch {
		case pStat.Success == 0:
			zeroPart.WriteString(line)

		case rate < threshold:
			slog.Warn("订阅成功率过低: "+u,
				"Rate", strconv.FormatFloat(rate*100, 'f', 1, 64)+"%",
				"Count", strconv.Itoa(pStat.Success)+"/"+strconv.Itoa(pStat.Total),
			)
			lowPart.WriteString(line)

		default:
			goodPart.WriteString(line)
		}
	}

	// 2. 组装最终 YAML 内容
	var finalSB strings.Builder
	finalSB.WriteString("# 订阅质量统计报告\n")
	finalSB.WriteString("# 生成时间: ")
	finalSB.WriteString(time.Now().Format(time.DateTime))
	finalSB.WriteString("\n\n")

	if goodPart.Len() > 0 {
		finalSB.WriteString("# 达标订阅列表 (>=")
		finalSB.WriteString(strconv.FormatFloat(threshold*100, 'f', 2, 64))
		finalSB.WriteString("%)\nsub-urls:\n")
		finalSB.WriteString(goodPart.String())
		finalSB.WriteString("\n")
	}

	if lowPart.Len() > 0 {
		finalSB.WriteString("# 未达标订阅列表 (<")
		finalSB.WriteString(strconv.FormatFloat(threshold*100, 'f', 2, 64))
		finalSB.WriteString("%)\nsub-urls-low:\n")
		finalSB.WriteString(lowPart.String())
		finalSB.WriteString("\n")
	}

	if zeroPart.Len() > 0 {
		finalSB.WriteString("# 成功率为 0 的订阅\nsub-urls-bad:\n")
		finalSB.WriteString(zeroPart.String())
	}

	// 3. 保存文件
	_ = method.SaveToStats([]byte(finalSB.String()), "subs-filter.yaml", "订阅统计")
}

// flagToCode 将 Emoji 国旗转换为两位 ISO 国家代码 (例如 🇯🇵 -> JP)
func flagToCode(flag string) string {
	runes := []rune(flag)
	if len(runes) != 2 {
		return ""
	}
	// Regional Indicator Symbol A is U+1F1E6. 'A' is U+0041.
	// Difference is 0x1F1A5
	c1 := runes[0] - 0x1F1A5
	c2 := runes[1] - 0x1F1A5
	return string([]rune{c1, c2})
}

// 辅助函数
func cmpFloat(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// CleanupMetadata 清理元数据，并为输出结果进行 map 隔离复制
func (pc *ProxyChecker) CleanupMetadata() {
	for i, result := range pc.results {
		if result.Proxy != nil {
			// 1. 创建一个新的干净 Map (浅拷贝)
			cleanProxy := make(map[string]any, len(result.Proxy))

			// 2. 将除了需要清理的元数据之外的字段复制到新 Map
			for k, v := range result.Proxy {
				if k == "sub_url" || k == "sub_tag" || k == "history_score" {
					continue
				}
				cleanProxy[k] = v
			}

			// 3. 将新 Map 替换回 results 数组中
			// 这样 all.yaml 会用这个干净的 Map
			// 而 history.yaml 依然保留着最初拥有 sub_url 和 history_score 的完整 Map
			pc.results[i].Proxy = cleanProxy
		}
	}
}
