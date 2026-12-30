// Package check 订阅检测主逻辑
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/biter777/countries"
	"github.com/juju/ratelimit"
	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/constant"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/samber/lo"
	"github.com/sinspired/subs-check-pro/v3/assets"
	"github.com/sinspired/subs-check-pro/v3/check/platform"
	"github.com/sinspired/subs-check-pro/v3/config"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
	"github.com/sinspired/subs-check-pro/v3/utils"
)

// 对外暴露变量，兼容GUI调用
var (
	Progress   atomic.Uint32 // 已检测数量（语义见算法）
	Available  atomic.Uint32 // 已可用数量（测速阶段完成,可用即+1）
	ProxyCount atomic.Uint32 // 总数（动态=总节点；分阶段=当前阶段规模）

	TotalBytes     atomic.Uint64
	UP             atomic.Uint64
	DOWN           atomic.Uint64
	ForceClose     atomic.Bool
	Successlimited atomic.Bool
	ProcessResults atomic.Bool

	Bucket *ratelimit.Bucket

	CheckStartTime    time.Time
	CheckEndTime      time.Time
	CheckDuration     time.Duration
	CheckTrafficTotal string

	Fetching atomic.Bool // 拉取订阅阶段
	Checking atomic.Bool // 检测阶段
)

// 存储测速和流媒体检测开关状态
var (
	speedON        bool
	mediaON        bool
	progressWeight ProgressWeight
)

// 用于精准剥离节点名称前缀与尾部生成标签的预编译正则
var (
	reOldPiratePrefix    = regexp.MustCompile(`^(?:🏴‍☠️?_\d+_?)+`)
	reSegSpeedTag        = regexp.MustCompile(`^[\d.]+[KMG]?B/s$`)
	reSegMediaTag        = regexp.MustCompile(`^(?:NF|D\+|GPT[⁺]?(?:-[A-Z]{2})?|CP[⁻]?|GM[⁺⁻]?(?:\?|ˀ)?(?:-[A-Z]{2})?|X|YT(?:-[A-Z]{2})?(?:[⁻ˣ])?|TK[⁻]?(?:-[^|]+)?|CL(?:ˀ)?(?:-[A-Z]{2})?|MU|SP(?:-[A-Z]{2})?)$`)
	reSegIPRiskTag       = regexp.MustCompile(`^(?:100|[1-9]?\d)%$`)
	reSegISPTag          = regexp.MustCompile(`^\[[^\[\]]+\]$`)
	reCountryTagCFRegion = regexp.MustCompile(`-([A-Z]{2})⁰`)
)

const MediaCheckMaxRetries = 3

// Result 存储节点检测结果
type Result struct {
	Proxy                     map[string]any
	Openai                    bool
	OpenaiWeb                 bool
	OpenaiRegion              string
	OpenaiTraceIP             string // ChatGPT Cloudflare Trace 返回的代理出口 IP。
	ClaudeTraceIP             string // Claude Cloudflare Trace 返回的代理出口 IP。
	Copilot                   bool
	CopilotAPI                bool
	CopilotRegion             string
	X                         bool
	XRegion                   string // X 自身的 Cloudflare Trace 地区，仅作为 Cloudflare 边缘地理信号。
	Youtube                   string
	YoutubePageRegion         string // YouTube 页面原始地区码，供最终交叉核验。
	YoutubeCNMarked           bool   // YouTube 命中 CN 隐形标记，不能将其地区码当作真实出口位置。
	YoutubePremiumUnsupported bool   // YouTube 页面可访问，但 Premium 未确认/不可用；政策页修正国家码时仍保留 ˣ。
	YoutubeNeedsPolicy        bool   // Premium 不可用或地区缺失，需要匿名 Google 政策页确认真实地区。
	GeminiNeedsPolicy         bool   // Gemini /sorry/，需要匿名 Google 政策页回退。
	GooglePolicyRegion        string // Google 匿名政策页识别的出口地区；与 YouTube/Gemini 属同一信号组。
	GooglePolicyNeeded        bool   // YouTube/Gemini 需要共用政策页回退。
	Netflix                   bool
	NetflixOriginal           bool
	NetflixRegion             string
	Google                    bool
	Cloudflare                bool
	Disney                    bool
	DisneyUnsupported         bool
	DisneyBanned              bool
	DisneyRegion              string
	Gemini                    platform.GeminiStatus
	TikTok                    string
	Claude                    bool
	ClaudeRegion              string
	ClaudeRegionUnconfirmed   bool
	MuseStatus                string
	MuseRegion                string
	Spotify                   bool
	SpotifyRegion             string
	IP                        string
	IPRisk                    string
	Country                   string
	CountryCodeTag            string
	ISPTag                    string
	IPDiagnostics             proxyutils.ProxyCountryDiagnostics `json:"-"`
	Speed                     int
}

// ProxyChecker 处理代理检测的主要结构体
type ProxyChecker struct {
	results     []Result
	resultChan  chan Result
	proxyCount  int
	threadCount int
	available   atomic.Int32

	aliveConcurrent int
	speedConcurrent int
	mediaConcurrent int

	aliveChan chan *ProxyJob
	speedChan chan *ProxyJob
	mediaChan chan *ProxyJob

	pt *ProgressTracker

	knownSubTags map[string]struct{}
	apiAudit     *apiSourceAudit // 整轮 IPAPI / GeoAPI 来源质量统计。

	// 用于回收失败但还有分数的历史节点、以及本次成功的节点
	historyChan chan map[string]any
	HistoryPool []map[string]any
	historyWg   sync.WaitGroup
}

// ProxyJob 在测活-测速-流媒体检测任务间传输信息
type ProxyJob struct {
	Client *ProxyClient
	Result Result

	CfLoc string
	CfIP  string

	doneOnce sync.Once

	aliveMarked atomic.Bool
	speedMarked atomic.Bool
	mediaMarked atomic.Bool

	Speed   int
	Latency time.Duration // 原有测活 HTTP 请求响应耗时

	NeedCF         bool
	IsCfAccessible bool
}

// Close 确保 ProxyJob 的底层资源(mihomo客户端)被正确释放一次。
func (job *ProxyJob) Close() {
	job.doneOnce.Do(func() {
		if job.Client != nil {
			// 在关闭前读取该节点消耗的总流量
			traffic := job.Client.BytesRead.Load() + job.Client.BytesWritten.Load()
			if traffic > 0 && job.Result.Proxy != nil {
				if subURL, ok := job.Result.Proxy["sub_url"].(string); ok && subURL != "" {
					proxyutils.SubStatsMutex.Lock()
					st := proxyutils.SubStats[subURL]
					st.Traffic += traffic // 累加流量到订阅统计中
					proxyutils.SubStats[subURL] = st
					proxyutils.SubStatsMutex.Unlock()
				}
			}

			job.Client.Close()
			job.Client = nil // 切断对底层资源的引用
		}
		// 切断map引用，释放内存
		job.Result.Proxy = nil
		job.Result = Result{}
	})
}

// calcSpeedConcurrency 根据总速度限制计算速度测试的最佳并发数。
func calcSpeedConcurrency(proxyCount int) int {
	if config.GlobalConfig.TotalSpeedLimit <= 0 {
		threadCount := min(proxyCount, config.GlobalConfig.Concurrent)
		fnSpeed := NewPowerDecay(32, 1.1, 32, 1)
		return min(config.GlobalConfig.Concurrent, RoundInt(fnSpeed(float64(threadCount))))
	}
	L := float64(config.GlobalConfig.TotalSpeedLimit) // 单位: MB/s
	r := float64(config.GlobalConfig.MinSpeed) / 1024 // 目标每线程吞吐: MB/s
	c := max(int(L/r), 1)
	c = min(c, config.GlobalConfig.Concurrent)
	return c
}

const (
	largeNodeThreshold    = 100_000
	largeShuffleChunkSize = 32_768
)

// shuffleProxyNodes 对超大节点集采用全局随机打散 + 小块智能乱序。
// 原 SmartShuffleByServer 会为整个列表建立 serverMeta 和 lastPos 大 map，
// 并在每个相邻冲突处向前扫描 ScanLimit 个候选；百万节点时这会造成很高的
// 临时内存和数千万至上亿次相似度比较。分块可将额外内存限制在一个小块内，
// 同时保留每块内的相似节点避让能力。
func shuffleProxyNodes(items []map[string]any, cfg proxyutils.ShuffleConfig) proxyutils.ShuffleConfig {
	if len(items) <= largeNodeThreshold {
		proxyutils.SmartShuffleByServer(items, cfg)
		return cfg
	}

	// 先对全量数据做一次全局乱序，避免分块边界保留原订阅顺序。
	rand.Shuffle(len(items), func(i, j int) {
		items[i], items[j] = items[j], items[i]
	})

	// 超大列表不再追求按总节点数线性增长的间距（百万节点下通常不可实现），
	// 而是在每个块内使用有界搜索，避免扫描开销随总节点数失控。
	cfg.Passes = 1
	cfg.ScanLimit = 32
	cfg.MinSpacing = 32
	slog.Debug("大规模节点采用分块乱序", "节点", len(items), "分块大小", largeShuffleChunkSize, "最小间距", cfg.MinSpacing, "搜索范围", cfg.ScanLimit)
	for start := 0; start < len(items); start += largeShuffleChunkSize {
		end := min(start+largeShuffleChunkSize, len(items))
		proxyutils.SmartShuffleByServer(items[start:end], cfg)
	}
	return cfg
}

func logLargeNodeMemory(stage string, nodeCount int) {
	if nodeCount < largeNodeThreshold {
		return
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	slog.Debug("大规模节点内存",
		"阶段", stage,
		"节点数", nodeCount,
		"Go堆分配MB", stats.HeapAlloc>>20,
		"Go堆占用MB", stats.HeapInuse>>20,
		"Go运行时SysMB", stats.Sys>>20,
		"堆对象数", stats.HeapObjects,
		"GC次数", stats.NumGC,
	)
}

// NewProxyChecker 创建新的检测器实例
func NewProxyChecker(proxyCount int) *ProxyChecker {
	threadCount := min(proxyCount, config.GlobalConfig.Concurrent)

	cAlive := config.GlobalConfig.AliveConcurrent
	cSpeed := config.GlobalConfig.SpeedConcurrent
	cMedia := config.GlobalConfig.MediaConcurrent

	// 分别设置测活\测速\媒体检测阶段并发数
	// 使用衰减算法,简单防呆设计
	aliveConc := 0
	speedConc := 0
	mediaConc := 0

	// 如果明确设置了正数
	if cAlive > 0 && cSpeed > 0 && cMedia > 0 {
		aliveConc = min(cAlive, proxyCount)
		speedConc = min(cSpeed, proxyCount)
		mediaConc = min(cMedia, proxyCount)
	} else {
		// 自动模式
		// 使用相对平滑的衰减方案
		fnAlive := NewLogDecay(400, 0.005, 400)
		fnMedia := NewExpDecay(400, 0.001, 100)
		if !speedON {
			fnMedia = NewExpDecay(400, 0.001, 150)
		}

		aliveConc = min(proxyCount, RoundInt(fnAlive(float64(threadCount))))
		speedConc = min(calcSpeedConcurrency(proxyCount), proxyCount)
		mediaConc = min(proxyCount, RoundInt(fnMedia(float64(threadCount))))

		// 超大线程数
		if threadCount > 1000 {
			slog.Info("除非你的 CPU 和路由器同时允许, 超过 1000 并发可能影响其它上网程序,如确有需求,请在配置文件分别指定测活-测速-媒体检测每个阶段并发数")
			slog.Info("已限制测活并发数", "并发", aliveConc)
		}
	}

	var speedChanLength int
	// 测速阶段的缓冲通道不用太大,以形成阻塞,避免测活浪费资源
	fnScLength := NewTanhDecay(100, 0.0004, float64(aliveConc))
	speedChanLength = RoundInt(fnScLength(float64(speedConc)))
	if !speedON {
		speedChanLength = 1 // 不启用测速时，设置为最小缓冲
	}

	return &ProxyChecker{
		proxyCount:  proxyCount,
		threadCount: threadCount,

		// 设置不同检测阶段的并发数
		aliveConcurrent: aliveConc,
		speedConcurrent: speedConc,
		mediaConcurrent: mediaConc,

		// 设置缓冲通道
		aliveChan: make(chan *ProxyJob, int(float64(aliveConc)*1.2)),
		speedChan: make(chan *ProxyJob, speedChanLength),
		mediaChan: make(chan *ProxyJob, mediaConc*2),

		// 设置进度跟踪
		pt: NewProgressTracker(proxyCount),

		knownSubTags: proxyutils.SnapshotSubTags(),
		apiAudit:     newAPISourceAudit(),

		historyChan: make(chan map[string]any, min(proxyCount, 4096)), // 独立收集协程会持续消费，无需按总节点数预分配缓冲
		HistoryPool: make([]map[string]any, 0),
	}
}

// Check 执行代理检测的主函数
func Check() ([]Result, []map[string]any, error) {
	proxyutils.ResetRenameCounter()
	ForceClose.Store(false)
	Successlimited.Store(false)
	ProcessResults.Store(false)

	ProxyCount.Store(0)
	Available.Store(0)
	Progress.Store(0)

	TotalBytes.Store(0)

	// 重置预计剩余时间计算
	ResetETA()

	// 初始化测速和流媒体检测开关
	speedON = config.GlobalConfig.SpeedTestURL != ""
	mediaON = config.GlobalConfig.MediaCheck

	// 标记订阅获取阶段开始
	Fetching.Store(true)
	CurrentStepName.Store("解析远程列表")
	// 获取订阅节点和之前成功的节点数量(已前置)
	proxies, rawCount, lastResultLength, historyResultLength, err := proxyutils.GetProxies(func(stepName string, done, total, available int) {
		CurrentStepName.Store(stepName)
		Progress.Store(uint32(done))
		ProxyCount.Store(uint32(total))
		Available.Store(uint32(available))
	})
	if err != nil {
		return nil, nil, fmt.Errorf("获取节点失败: %w", err)
	}
	slog.Info("已获取节点", "数量", rawCount)
	slog.Info("去重后节点", "数量", len(proxies))

	proxyutils.ClearCache()

	debug.FreeOSMemory()
	logLargeNodeMemory("订阅去重后", len(proxies))

	Available.Store(0)
	Progress.Store(0)
	ProxyCount.Store(0)

	if lastResultLength > 0 {
		slog.Info("已加载上次检测可用节点", "数量", lastResultLength)
	}

	if historyResultLength > 0 {
		slog.Info("已加载历次检测可用节点", "数量", historyResultLength)
	}

	// 提前初始化 Mihomo DNS，确保 ProxyIP / Server / 级联裂变共享用户配置的 Resolver。
	SetupMihomoDNS()

	// 对带有 proxyip=<域名> 的节点保留原节点并按解析出的 IP 裂变新节点。
	expandStarted := time.Now()
	proxies = expandSplitNodes(proxies)
	if len(proxies) >= largeNodeThreshold {
		slog.Info("节点裂变处理完成", "数量", len(proxies), "耗时", time.Since(expandStarted).Round(time.Millisecond))
		// expandSplitNodes 已返回，DNS 结果 map 和裂变去重索引不再被引用。
		// 在乱序阶段开始前回收，避免 DNS 裂变临时数据占用后续阶段的内存预算。
		debug.FreeOSMemory()
	}
	logLargeNodeMemory("域名裂变后", len(proxies))

	CurrentStepName.Store("节点乱序")
	shuffleStarted := time.Now()

	// 假设有 15 个相似的 IP/域名
	calcMinSpacing := max(config.GlobalConfig.Concurrent*5, len(proxies)/15)

	// 随机乱序并根据 IP/域名/真实Host 打乱节点顺序, 减少测速直接测死的概率
	cfg := proxyutils.ShuffleConfig{
		Threshold:  float64(config.GlobalConfig.Threshold),
		Passes:     3,
		MinSpacing: calcMinSpacing,
		ScanLimit:  config.GlobalConfig.Concurrent * 2,
	}

	// 获取动态映射的 CIDR 和 域名层级 文本
	cidr, domainLevel := proxyutils.ThresholdToLevel(cfg.Threshold)

	// 设置之前成功的节点顺序在前
	headSize := lastResultLength

	if len(proxies) > headSize && headSize > 0 {
		tail := proxies[headSize:]
		cfg = shuffleProxyNodes(tail, cfg)
		// 动态输出到终端日志
		slog.Info(fmt.Sprintf("节点乱序, 相同 CIDR %s 或 %s 最小间距: %d", cidr, domainLevel, cfg.MinSpacing))
		slog.Info("上次成功节点未乱序", "count", headSize)
	} else {
		cfg = shuffleProxyNodes(proxies, cfg)
		// 动态输出到终端日志
		slog.Info(fmt.Sprintf("节点乱序, 相同 CIDR %s 或 %s 最小间距: %d", cidr, domainLevel, cfg.MinSpacing))
	}
	slog.Info("节点乱序完成", "数量", len(proxies), "耗时", time.Since(shuffleStarted).Round(time.Millisecond))
	logLargeNodeMemory("节点乱序后", len(proxies))

	CurrentStepName.Store("获取订阅完成")
	if len(proxies) == 0 {
		slog.Info("没有需要检测的节点")
		return nil, nil, nil
	}

	// 标记订阅获取阶段结束
	Fetching.Store(false)
	Checking.Store(true)

	checker := NewProxyChecker(len(proxies))

	results, historyPool, err := checker.run(proxies)
	checker = nil //nolint:ineffassign
	return results, historyPool, err
}

// Run 运行检测流程
func (pc *ProxyChecker) run(proxies []map[string]any) ([]Result, []map[string]any, error) {
	CurrentStepName.Store("初始化检测")
	// 限速设置
	limit := config.GlobalConfig.TotalSpeedLimit
	if limit <= 0 {
		limit = 100 // 默认最大 100MB/s
	}
	rate := float64(limit) * 1024 * 1024
	capacity := int64(rate / 10)
	Bucket = ratelimit.NewBucketWithRate(rate, capacity)

	// // 初始化全局上下文
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 如果 MaxMindDBPath 为空会自动使用 subs-check-pro 内置数据库
	geoDB, err := assets.OpenMaxMindDB(config.GlobalConfig.MaxMindDBPath)
	if err != nil {
		slog.Debug(fmt.Sprintf("打开 MaxMind 数据库失败: %v", err))
		geoDB = nil
	}

	// 确保数据库在函数结束时关闭
	if geoDB != nil {
		defer func() {
			if err := geoDB.Close(); err != nil {
				slog.Debug(fmt.Sprintf("关闭 MaxMind 数据库失败: %v", err))
			}
		}()
	}

	slog.Info("开始检测节点")

	// 记录开始检测时间
	CheckStartTime = time.Now()

	// 组装参数
	args := []any{
		"enable-speedtest", speedON,
		"media-check", mediaON,
		"drop-bad-cf-nodes", config.GlobalConfig.DropBadCfNodes,
	}

	// 流水线并发参数
	if config.GlobalConfig.AliveConcurrent <= 0 || config.GlobalConfig.SpeedConcurrent <= 0 || config.GlobalConfig.MediaConcurrent <= 0 {
		args = append(args,
			"auto-concurrent", true, "concurrent", config.GlobalConfig.Concurrent,
			":alive", pc.aliveConcurrent,
		)
		if speedON {
			args = append(args, ":speed", pc.speedConcurrent)
		}
		if mediaON {
			args = append(args, ":media", pc.mediaConcurrent)
		}
	} else {
		args = append(args,
			"concurrent", config.GlobalConfig.Concurrent,
			":alive", pc.aliveConcurrent)
		if speedON {
			args = append(args, ":speed", pc.speedConcurrent)
		}
		if mediaON {
			args = append(args, ":media", pc.mediaConcurrent)
		}
	}
	// 只有在 >0 时才输出
	if config.GlobalConfig.SuccessLimit > 0 {
		args = append(args, "success-limit", config.GlobalConfig.SuccessLimit)
	}
	if config.GlobalConfig.TotalSpeedLimit > 0 && speedON {
		args = append(args, "total-speed-limit", config.GlobalConfig.TotalSpeedLimit)
	}

	// 再追加剩余参数
	args = append(args,
		"timeout", config.GlobalConfig.Timeout,
	)

	if speedON {
		args = append(args,
			"min-speed", config.GlobalConfig.MinSpeed,
			"download-timeout", config.GlobalConfig.DownloadTimeout,
			"download-mb", config.GlobalConfig.DownloadMB,
		)
	}

	if config.GlobalConfig.UseLastResult {
		args = append(args, "use-last-result", true)
	}

	if config.GlobalConfig.UseHistoryResult {
		args = append(args, "use-history-result", true)
	}

	args = append(args, "analysis", "true")

	// 添加 isp 检测参数
	cfgISP := config.GlobalConfig

	hasISPAPIKey := cfgISP.ISPCheckAPIKeyIPAPI != "" || cfgISP.ISPCheckAPIKeyIPData != "" || cfgISP.ISPCheckAPIKeyIPLocate != "" || cfgISP.ISPCheckAPIKeyProxyCheck != ""

	isISPCheck := cfgISP.ISPCheck && hasISPAPIKey

	args = append(args, "isp-check", isISPCheck)

	if config.GlobalConfig.SuccessRate > 0 {
		r := fmt.Sprintf("%.1f%%", config.GlobalConfig.SuccessRate*100)
		args = append(args, "success-rate", r)
	}

	enableIPv6 := config.GlobalConfig.EnableIPv6

	args = append(args, "ipv6", enableIPv6)

	// Mihomo DNS 已在裂变前初始化；这里仅向检测引擎传递自定义 DNS 开关。

	hasCustomDNS := len(config.GlobalConfig.NameServer) > 0 || len(config.GlobalConfig.ProxyServerNameserver) > 0 || len(config.GlobalConfig.ProxyServerNameserverPolicy) > 0

	if hasCustomDNS {
		args = append(args, "custom-dns", hasCustomDNS)
	}

	// 最终日志调用
	slog.Info("当前参数", args...)

	// 监测 ForceClose
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ForceClose.Load() {
					slog.Warn("用户手动结束检测,等待收集结果")
					cancel()
					return
				}
			}
		}
	}()

	// // 进度显示 —— 使用关闭信号并等待 showProgress 完成
	// doneCh := make(chan struct{})
	// finishedCh := make(chan struct{})

	// if config.GlobalConfig.PrintProgress {
	// 	go func() {
	// 		pc.showProgress(doneCh)
	// 		close(finishedCh)
	// 	}()
	// }

	// 计算预计剩余时间
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				UpdateETA()
				return
			case <-ticker.C:
				SnapshotRate()
				UpdateETA()
			}
		}
	}()

	CurrentStepName.Store("检测中")

	// 启动本机网络健康探针：独立于代理，直连探测本机网络是否被检测流量拖垮。
	// 使用独立 ctx，不随「达到成功数量限制」的 cancel 提前停止，检测收尾后统一关闭。
	probeCtx, probeCancel := context.WithCancel(context.Background())
	defer probeCancel()
	netGuardOn := config.GlobalConfig.NetGuard
	// 三个阶段各一个闸门，容量即各自配置的自然并发上限（网络健康时不产生任何额外限制）：
	//   测活 = 测活并发；测速 = 测速并发；
	//   媒体 = 媒体并发 × 平台数（每个节点会同时跑多个平台检测，闸门按「单平台任务」计）。
	// 复核预算 = 总节点数的 5%（至少 20），避免死节点被整体复测拖慢检测。
	// 由配置项 net-guard 控制，关闭后不启动探针，Acquire/Release/WaitSettled 均为空操作。
	if netGuardOn {
		caps := utils.GateCaps{Alive: pc.aliveConcurrent}
		if speedON {
			caps.Speed = pc.speedConcurrent
		}
		if mediaON {
			caps.Media = pc.mediaConcurrent * len(config.GlobalConfig.Platforms)
		}
		utils.NetGuard.Start(probeCtx, caps, max(20, pc.proxyCount/20))
	}

	pc.historyWg.Add(1)
	go func() {
		defer pc.historyWg.Done()
		for node := range pc.historyChan {
			pc.HistoryPool = append(pc.HistoryPool, node)
		}
	}()

	// 启动流水线阶段
	go pc.distributeJobs(proxies, ctx)
	go pc.runAliveStage(ctx, geoDB)
	go pc.runSpeedStage(ctx, cancel)
	pc.runMediaStageAndCollect(geoDB, ctx, cancel)

	// 流水线已结束，停止探针，并输出保护机制是否介入的摘要，便于定位「变慢」是否与保护有关
	probeCancel()
	if netGuardOn {
		if text, intervened := utils.NetGuard.Summary(); intervened {
			slog.Info(text)
		}
	}

	// 关闭历史节点收集并按分数排序
	close(pc.historyChan)
	pc.historyWg.Wait()

	sort.Slice(pc.HistoryPool, func(i, j int) bool {
		scoreI, _ := extractScore(pc.HistoryPool[i]["history_score"])
		scoreJ, _ := extractScore(pc.HistoryPool[j]["history_score"])
		return scoreI > scoreJ
	})

	CurrentStepName.Store("处理结果")

	// 确保进度显示到 100%
	pc.pt.Finalize()

	if config.GlobalConfig.SuccessLimit > 0 && pc.available.Load() >= config.GlobalConfig.SuccessLimit {
		slog.Info(fmt.Sprintf("达到成功节点数量限制 %d, 收集结果完成。", config.GlobalConfig.SuccessLimit))
	}

	// 标记检测完成，开始处理结果，保存，上传等
	ProcessResults.Store(true)

	// 重置预计剩余时间计算
	ETASeconds.Store(0)

	// 计算本次检测所有订阅文件的体积
	var totalSubSize uint64
	for _, stat := range proxyutils.SubStats {
		totalSubSize += uint64(stat.Size)
	}

	totalSubSizeStr := utils.FormatTraffic(totalSubSize)

	slog.Info(fmt.Sprintf("可用节点数量: %d", len(pc.results)))

	totalBytes := TotalBytes.Load()

	CheckTrafficTotal = utils.FormatTraffic(totalBytes)

	// 总流量 = 订阅文件大小 + 检测流量
	totalTraffic := totalSubSize + totalBytes
	totalTrafficStr := utils.FormatTraffic(totalTraffic)

	slog.Info(fmt.Sprintf("检测消耗流量: %s", CheckTrafficTotal))

	slog.Debug("流量", "UP", UP.Load(), "DOWN", DOWN.Load())

	// 计算检测用时
	CheckEndTime = time.Now()
	CheckDuration = time.Since(CheckStartTime)

	CurrentStepName.Store("生成检测报告")
	time.Sleep(10 * time.Second)

	// 仅当本次检测中出现过拥塞，才等本机网络（NAT 连接表 / DNS / 队列）恢复后再保存、上传、通知，
	// 否则紧随其后的请求容易撞上残余拥塞而超时。没出现过拥塞时立即返回，最多等 15s。
	utils.NetGuard.WaitSettled(context.Background(), 15*time.Second)

	// 1. 深度分析 (利用上一步的成功率进行排序，生成 analysis yaml)
	pc.GenerateAnalysisReport()

	slog.Info("消耗流量统计", "总计", totalTrafficStr, "订阅", totalSubSizeStr, "检测", CheckTrafficTotal)

	// 2. 清理元数据 (删除 sub_url 等字段，防止污染最终配置)
	pc.CleanupMetadata()

	// 手动解除引用
	for i := range proxies {
		proxies[i] = nil
	}

	Bucket = nil //nolint:ineffassign

	CurrentStepName.Store("释放检测内存")

	// 在保存上传之前直接归还内存
	debug.FreeOSMemory()

	// 标记结束
	Checking.Store(false)

	return pc.results, pc.HistoryPool, nil
}

// distributeJobs 分发代理任务
func (pc *ProxyChecker) distributeJobs(proxies []map[string]any, ctx context.Context) {
	defer close(pc.aliveChan)

	concurrency := min(pc.proxyCount, pc.aliveConcurrent)
	var wg sync.WaitGroup

	// 使用原子索引来分发任务
	var proxyIndex atomic.Int64
	proxyIndex.Store(-1) // 初始化为 -1

	// 定义主动 GC 的阈值
	var gcThreshold = config.GlobalConfig.GCThreshold
	if gcThreshold == 0 {
		gcThreshold = 20000
	}

	// 启动工作协程池
	for range concurrency {
		wg.Go(func() {
			for {
				// 原子地获取下一个代理索引
				index := proxyIndex.Add(1)
				if index >= int64(len(proxies)) {
					return // 所有代理都已处理完毕
				}

				if checkCtxDone(ctx) {
					// 收到终止信号，将当前队列未处理的历史节点无伤抢救下来
					pc.scoreAndRecycle(proxies[index], "untested", 0, nil)
					proxies[index] = nil
					continue // 这里用 continue 继续消耗数组完成抢救
				}

				mapping := proxies[index]

				// 任务取出后，立即断开源切片的引用
				// 此时，如果 mapping 没被后续 CreateClient 引用，它就是垃圾；
				// 如果 mapping 被传给了 Client，等 Job.Close() 时它也会变成垃圾。
				proxies[index] = nil

				// 周期性强制归还内存
				// 只有当索引达到阈值倍数时触发
				if index > 0 && index%gcThreshold == 0 {
					go func(currentIdx int64) {
						slog.Debug("已处理 " + strconv.FormatInt(currentIdx, 10) + " 个节点，正在执行主动内存回收...")
						debug.FreeOSMemory()
					}(index)
				}

				cli := CreateClient(mapping)
				if cli == nil {
					// 创建失败：视为 alive 完成（失败），不进入 speed/media
					pc.pt.CountAlive(false)
					// 底层生成故障视为死节点
					pc.scoreAndRecycle(mapping, "alive_fail", 0, nil)
					continue
				}

				job := &ProxyJob{
					Client: cli,
					Result: Result{Proxy: mapping},
				}
				job.NeedCF = config.GlobalConfig.DropBadCfNodes

				// 当 aliveChan 满时会阻塞
				select {
				case pc.aliveChan <- job:
				case <-ctx.Done():
					job.Close()
					return
				}
			}
		})
	}

	// 等待所有工作协程完成
	wg.Wait()
	// 分发结束，再次强制清理（此时 proxies 切片虽然 length 很大，但全是 nil）
	debug.FreeOSMemory()
}

// 测活
func (pc *ProxyChecker) runAliveStage(ctx context.Context, db *maxminddb.Reader) {
	// 根据是否启用测速，延迟关闭下一个阶段的通道。
	if speedON {
		defer close(pc.speedChan)
	} else {
		close(pc.speedChan)
		defer close(pc.mediaChan)
	}

	var wg sync.WaitGroup
	concurrency := pc.aliveConcurrent
	pc.pt.currentStage.Store(0)

	for range concurrency {
		wg.Go(func() {
			for job := range pc.aliveChan {
				if checkCtxDone(ctx) {
					if job.aliveMarked.CompareAndSwap(false, true) {
						pc.pt.CountAlive(false)
					}
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 抢救
					job.Close()
					continue
				}
				// 自适应闸门（net-guard 关闭或网络健康时几乎零开销）：
				// 仅当本机网络真的连不上外网时才收紧同时在途的测活数（最低保留 1/2），恢复后自动加回。
				if !utils.NetGuard.Acquire(ctx, utils.GateAlive) {
					if job.aliveMarked.CompareAndSwap(false, true) {
						pc.pt.CountAlive(false)
					}
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 抢救
					job.Close()
					continue
				}

				// 节点测活：直接记录本次 HEAD 请求的响应耗时，不额外发送延迟测试请求。
				isAlive, latency := checkAlive(job, ctx)

				// 拥塞期间失败：用有限的预算复核一次，避免把「本来存活」的节点误判为死亡。
				// 不等待网络恢复，只做一次短暂抖动后重测，且预算用尽后不再复核。
				if !isAlive && !checkCtxDone(ctx) && utils.NetGuard.TakeRecheck() {
					slog.Debug("拥塞期间测活失败，复核一次", "Name", job.Client.mProxy.Name())
					select {
					case <-ctx.Done():
					case <-time.After(time.Duration(300+rand.IntN(500)) * time.Millisecond):
					}
					if !checkCtxDone(ctx) {
						isAlive, latency = checkAlive(job, ctx)
					}
				}
				utils.NetGuard.Release(utils.GateAlive)
				job.Latency = latency

				if !isAlive {
					// 记录非存活
					if job.aliveMarked.CompareAndSwap(false, true) {
						pc.pt.CountAlive(false)
					}
					pc.scoreAndRecycle(job.Result.Proxy, "alive_fail", 0, nil) // 失败打分扣除
					job.Close()
					continue // 不进入 speed/media
				}

				// 延迟过滤直接复用测活请求耗时。0 表示关闭阈值限制。
				// 未通过的节点不进入测速/媒体阶段，也不会占用 success-limit 名额。
				if !latencyWithinLimit(job.Latency, config.GlobalConfig.MaxLatency) {
					if job.aliveMarked.CompareAndSwap(false, true) {
						pc.pt.CountAlive(false)
					}
					slog.Debug("节点响应延迟超过阈值",
						"Name", job.Client.mProxy.Name(),
						"延迟毫秒", float64(job.Latency)/float64(time.Millisecond),
						"阈值毫秒", config.GlobalConfig.MaxLatency,
					)
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil)
					job.Close()
					continue
				}

				// CF 过滤
				if job.NeedCF {
					job.IsCfAccessible, job.CfLoc, job.CfIP = platform.CheckCloudflare(job.Client.Client)
					if config.GlobalConfig.DropBadCfNodes && !job.IsCfAccessible {
						// 记录丢弃
						if job.aliveMarked.CompareAndSwap(false, true) {
							pc.pt.CountAlive(false)
						}
						pc.scoreAndRecycle(job.Result.Proxy, "alive_fail", 0, nil) // 视为故障
						job.Close()
						continue
					}
				}

				// 地区过滤
				if !job.checkJobLocation(db, ctx) {
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 未通过地区过滤，算作无伤丢弃，保留原分数
					job.Close()
					continue
				}

				// 通过全部过滤，记录为存活
				if job.aliveMarked.CompareAndSwap(false, true) {
					pc.pt.CountAlive(true)
				}

				// 流转
				if speedON {
					select {
					case pc.speedChan <- job:

					case <-ctx.Done():
						pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil)
						job.Close()
					}
				} else {
					// 无测速时：通过 alive 即可视为“可用”，确保 Available 与最终可用数量一致
					if job.speedMarked.CompareAndSwap(false, true) {
						pc.incrementAvailable()
					}
					select {
					case pc.mediaChan <- job:
					case <-ctx.Done():
						pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil)
						job.Close()
					}
				}
			}
		})
	}
	wg.Wait()

	// alive 阶段闭合：分阶段算法据此确定下一阶段规模
	pc.pt.FinishAliveStage()
}

// 测速
func (pc *ProxyChecker) runSpeedStage(ctx context.Context, cancel context.CancelFunc) {
	if !speedON {
		return
	}
	defer close(pc.mediaChan)

	// 确保达到成功节点数量限制的日志只输出一次
	var stopOnce sync.Once

	var wg sync.WaitGroup
	concurrency := pc.speedConcurrent

	for range concurrency {
		wg.Go(func() {
			for job := range pc.speedChan {
				if checkCtxDone(ctx) {
					if job.speedMarked.CompareAndSwap(false, true) {
						pc.pt.CountSpeed(false)
					}
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 抢救
					job.Close()
					continue
				}
				// 测速闸门：本机网络拥塞时收紧同时下载的节点数（网络健康时不阻塞）
				if !utils.NetGuard.Acquire(ctx, utils.GateSpeed) {
					if job.speedMarked.CompareAndSwap(false, true) {
						pc.pt.CountSpeed(false)
					}
					pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 抢救
					job.Close()
					continue
				}
				getBytes := func() uint64 { return job.Client.BytesRead.Load() }
				speed, _, err := platform.CheckSpeed(job.Client.Client, Bucket, getBytes)
				utils.NetGuard.Release(utils.GateSpeed)
				success := err == nil && speed >= config.GlobalConfig.MinSpeed
				if job.speedMarked.CompareAndSwap(false, true) {
					pc.pt.CountSpeed(success)
					// 仅在测速成功时计入可用数量
					if success {
						pc.incrementAvailable()
					}
				}
				if !success {
					pc.scoreAndRecycle(job.Result.Proxy, "speed_fail", 0, nil) // 失败打分扣除
					job.Close()
					continue
				}
				job.Speed = speed

				if config.GlobalConfig.SuccessLimit > 0 && pc.available.Load() >= config.GlobalConfig.SuccessLimit {
					stopOnce.Do(func() {
						Successlimited.Store(true)
						var msg string
						if mediaON {
							if speedON {
								msg = "达到成功节点数量限制 " +
									strconv.Itoa(int(config.GlobalConfig.SuccessLimit)) +
									", 等待测速和媒体检测任务完成..."
							} else {
								msg = "达到成功节点数量限制 " +
									strconv.Itoa(int(config.GlobalConfig.SuccessLimit)) +
									", 等待媒体检测任务完成..."
							}
						} else {
							if speedON {
								msg = "达到成功节点数量限制 " +
									strconv.Itoa(int(config.GlobalConfig.SuccessLimit)) +
									", 等待测速和节点重命名任务完成..."
							} else {
								msg = "达到成功节点数量限制 " +
									strconv.Itoa(int(config.GlobalConfig.SuccessLimit)) +
									", 等待节点重命名任务完成..."
							}
						}
						slog.Warn(msg)
						cancel()
					})
				}

				// 流转
				pc.mediaChan <- job
			}
		})
	}
	wg.Wait()

	// speed 阶段闭合：分阶段算法据此确定媒体阶段规模
	pc.pt.FinishSpeedStage()
}

// 流媒体检测 + 收集结果
func (pc *ProxyChecker) runMediaStageAndCollect(db *maxminddb.Reader, ctx context.Context, cancel context.CancelFunc) {
	var wg sync.WaitGroup
	resultLength := pc.mediaConcurrent
	if config.GlobalConfig.SuccessLimit != 0 {
		resultLength = int(config.GlobalConfig.SuccessLimit)
	}

	pc.resultChan = make(chan Result, resultLength)

	// 已进入媒体阶段的节点需要完成检测；停止信号只阻止尚未进入最终结果的任务。
	mediaCtx := context.Background()

	// 设置成功数量限制
	var stopOnce sync.Once

	// 收集结果
	var collectorWg sync.WaitGroup
	collectorWg.Go(func() {
		pc.collectResults()
	})

	// 启动 workers（确保 collector 已启动以避免阻塞在无缓冲时）
	concurrency := pc.mediaConcurrent
	for range concurrency {
		wg.Go(func() {
			for job := range pc.mediaChan {
				if !speedON {
					// 只在没开启测速时接受媒体检测停止信号
					// 丢弃结果
					if checkCtxDone(ctx) {
						if job.mediaMarked.CompareAndSwap(false, true) {
							pc.pt.CountMedia()
						}
						pc.scoreAndRecycle(job.Result.Proxy, "untested", 0, nil) // 抢救
						job.Close()
						continue
					}

					// 设置成功数量限制
					if config.GlobalConfig.SuccessLimit > 0 && pc.available.Load() >= config.GlobalConfig.SuccessLimit {
						stopOnce.Do(func() {
							Successlimited.Store(true)
							pc.pt.FinishAliveStage()
							if mediaON {
								slog.Warn(fmt.Sprintf("达到成功节点数量限制 %d, 等待媒体检测任务完成...", config.GlobalConfig.SuccessLimit))
								slog.Warn("测活模式将丢弃多余结果")
							} else {
								slog.Warn(fmt.Sprintf("达到成功节点数量限制 %d, 等待节点重命名任务完成...", config.GlobalConfig.SuccessLimit))
								slog.Warn("测活模式将丢弃多余结果")
							}

							cancel()
						})
					}
				}

				if mediaON {
					// ctx 可能因手动停止或达到数量限制而取消；已进入最终结果队列的节点仍须完成媒体检测。
					// 各平台请求由 mediaClient.Timeout 控制，不会无限等待。
					mediaCheck(job, db, mediaCtx)
				}

				pc.updateProxyName(&job.Result, job.Client, job.Speed, db, job.CfLoc, job.CfIP, ctx)
				if pc.apiAudit != nil {
					pc.apiAudit.Record(job.Result)
				}

				// 记录节点下载速度
				job.Result.Speed = job.Speed

				// 成功节点打分并入池
				pc.scoreAndRecycle(job.Result.Proxy, "success", job.Speed, &job.Result)

				// 将结果发送到 collector
				pc.resultChan <- job.Result

				if job.mediaMarked.CompareAndSwap(false, true) {
					pc.pt.CountMedia()
				}

				job.Close()
			}
		})
	}

	// 等待所有 worker 完成，再关闭 pc.resultChan，让 collector 退出
	wg.Wait()
	close(pc.resultChan)
	collectorWg.Wait()

	// 最后一次刷新并返回收集结果
	pc.pt.refresh()
	if pc.apiAudit != nil {
		pc.apiAudit.LogSummary()
	}
	ProcessResults.Store(true)
}

// collectResults 收集检测结果
func (pc *ProxyChecker) collectResults() {
	for result := range pc.resultChan {
		pc.results = append(pc.results, result)
	}
}

// latencyWithinLimit 判断测活 HTTP 请求耗时是否低于配置阈值；0 表示不限制。
func latencyWithinLimit(elapsed time.Duration, maxLatencyMS int) bool {
	return maxLatencyMS <= 0 || (elapsed >= 0 && elapsed < time.Duration(maxLatencyMS)*time.Millisecond)
}

// checkAlive 使用原有谷歌 HEAD 请求执行存活检测，并返回同一次请求的响应耗时。
func checkAlive(job *ProxyJob, ctx context.Context) (bool, time.Duration) {
	started := time.Now()
	gstatic, err := platform.CheckGstatic(job.Client.Client, ctx)
	elapsed := time.Since(started)
	if err == nil && gstatic {
		return true, elapsed
	}
	slog.Debug("测活出错", "Name", job.Client.mProxy.Name(), "error", err)
	return false, elapsed
}

// mediaCheck 并发检测所有媒体解锁平台
func mediaCheck(job *ProxyJob, db *maxminddb.Reader, ctx context.Context) {
	mediaTimeout := config.GlobalConfig.MediaCheckTimeout
	if mediaTimeout <= 0 {
		mediaTimeout = 10
	}

	mediaClient := &http.Client{
		Transport: job.Client.Transport,
		Timeout:   time.Duration(mediaTimeout) * time.Second,
	}

	plats := config.GlobalConfig.Platforms

	var wg sync.WaitGroup
	for _, plat := range plats {
		wg.Go(func() {
			// 媒体闸门：按「单平台任务」限制全局并发。这里刻意用 Background 而不是 ctx：
			// 达到成功数量上限后 ctx 会被取消，但已进入媒体阶段的节点仍要完整检测完，不能被闸门跳过。
			utils.NetGuard.Acquire(context.Background(), utils.GateMedia)
			defer utils.NetGuard.Release(utils.GateMedia)
			checkOnePlatform(job, plat, mediaClient, db, ctx)
		})
	}
	wg.Wait()
	finalizeMediaRegionEvidence(job, mediaClient, ctx)

}

// finalizeMediaRegionEvidence 在所有用户启用的平台检测结束后，统一做一次地区交叉核验。
// Google（YouTube/Gemini/政策页）只算一个来源组；Cloudflare（GPT/Claude Trace）只修正 CDN 后缀，
// 不参与真实出口国家投票。至少两个独立服务组一致时，才修正 IP 地理库的首段国家码。
func finalizeMediaRegionEvidence(job *ProxyJob, httpClient *http.Client, ctx context.Context) {
	if job == nil {
		return
	}

	// YouTube 与 Gemini 都能直接解析地区但结果冲突时，用匿名政策页作 Google 组内裁决。
	// 不冲突时不增加请求；YouTube 未命中 CN 隐形标记但 Premium/地区需要核验，
	// 或 Gemini 触发 /sorry/ 时，才触发同一个匿名政策页请求。命中 YT-CNˣ 本身不触发请求。
	if googleSignalsConflict(job.Result) {
		job.Result.GooglePolicyNeeded = true
	}

	if job.Result.GooglePolicyNeeded {
		var country string
		err := mediaRetry(ctx, func() error {
			var lookupErr error
			country, lookupErr = platform.GetGoogleCountry(httpClient)
			return lookupErr
		})
		if err == nil && isValidRegionCode(country) {
			country = strings.ToUpper(country)
			job.Result.GooglePolicyRegion = country
			if job.Result.GeminiNeedsPolicy {
				job.Result.Gemini = platform.CheckGeminiByCountry(country)
			}
			if job.Result.YoutubeNeedsPolicy && !job.Result.YoutubeCNMarked {
				// 政策页确认真实出口国家；如果 YouTube 已明确判定 Premium 不可用，统一保留 ˣ。
				// 仅缺少 Premium 正向标记时不凭空增加 ˣ。
				premiumSuffix := ""
				if job.Result.YoutubePremiumUnsupported || strings.HasSuffix(job.Result.Youtube, "ˣ") || strings.HasSuffix(job.Result.Youtube, "⁻") {
					premiumSuffix = "ˣ"
				}
				job.Result.Youtube = country + premiumSuffix
			}
		}
	}

	// 已有明确的 Cloudflare 地区结论时避免重复请求；缺失或来源冲突时，才用 X Trace 补充。
	// X 首页可用性已由 CheckX 独立确认；Trace 只提供地区信号，不参与解锁判断。
	if job.Result.X && cloudflareRegion(job.Result) == "" {
		if region, err := platform.CheckXCloudflareRegion(httpClient); err == nil && isValidRegionCode(region) {
			job.Result.XRegion = strings.ToUpper(region)
		}
	}

}

func googleSignalsConflict(result Result) bool {
	if result.YoutubeCNMarked {
		return false // YouTube 的 CNˣ 是特殊标记，不拿页面 CN 码与 Gemini 直接比较。
	}
	youtubeRegion := strings.ToUpper(strings.TrimSpace(result.YoutubePageRegion))
	geminiRegion := strings.ToUpper(strings.TrimSpace(result.Gemini.Region))
	return isValidRegionCode(youtubeRegion) && isValidRegionCode(geminiRegion) && youtubeRegion != geminiRegion
}

func isValidRegionCode(region string) bool {
	region = strings.TrimSpace(region)
	return len(region) == 2 && region[0] >= 'A' && region[0] <= 'Z' && region[1] >= 'A' && region[1] <= 'Z'
}

// cloudflareRegion 将 GPT、Claude、X 与独立 Cloudflare Trace 合并成一个来源组，不重复计为独立网络来源。
func cloudflareRegion(result Result) string {
	counts := make(map[string]int, 4)
	total := 0
	for _, region := range []string{result.OpenaiRegion, result.ClaudeRegion, result.XRegion, result.IPDiagnostics.CFTraceRegion} {
		region = strings.ToUpper(strings.TrimSpace(region))
		if !isValidRegionCode(region) {
			continue
		}
		counts[region]++
		total++
	}
	if total == 0 {
		return ""
	}
	bestRegion, bestCount := "", 0
	for region, count := range counts {
		if count > bestCount {
			bestRegion, bestCount = region, count
		} else if count == bestCount {
			bestRegion = ""
		}
	}
	if bestCount*2 <= total {
		return ""
	}
	return bestRegion
}

// googleRegion 将 YouTube、Gemini 和政策页合并为一个 Google 来源组。
func googleRegion(result Result) string {
	if region := strings.ToUpper(strings.TrimSpace(result.GooglePolicyRegion)); isValidRegionCode(region) {
		return region
	}

	var candidates []string
	if !result.YoutubeCNMarked && !result.YoutubeNeedsPolicy {
		if region := strings.ToUpper(strings.TrimSpace(result.YoutubePageRegion)); isValidRegionCode(region) {
			candidates = append(candidates, region)
		}
	}
	if region := strings.ToUpper(strings.TrimSpace(result.Gemini.Region)); isValidRegionCode(region) &&
		(result.Gemini.Access == platform.AccessNormal || result.Gemini.Access == platform.AccessRegionOnly) {
		// 只有 Gemini 页面直接可用，或 /sorry/ 后由匿名政策页确认支持地区，才参与 Google 位置投票。
		// AccessBlocked / AccessSuspect / AccessUnknown 都不作为真实出口位置证据，尤其不能让 YT-CNˣ 的 Google 标记污染 IP 共识。
		candidates = append(candidates, region)
	}
	if len(candidates) == 0 {
		return ""
	}
	first := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate != first {
			return "" // 同一 Google 来源组内部出现冲突，不能重复计票。
		}
	}
	return first
}

// inferIndependentPlatformRegion 只使用独立服务商提供的地区信号；同一服务商的多个页面不会重复计票。
func inferIndependentPlatformRegion(result Result) string {
	return inferIndependentPlatformRegionWithISP(result, "")
}

// inferIndependentPlatformRegionWithISP 将有 API Key 的 ISP 查询作为一个独立来源组。
func independentPlatformRegionSources(result Result, ispRegion string) map[string]string {
	sources := make(map[string]string, 8)
	add := func(name, region string) {
		region = strings.ToUpper(strings.TrimSpace(region))
		if isValidRegionCode(region) {
			sources[name] = region
		}
	}

	add("google", googleRegion(result))
	if result.Copilot && result.CopilotAPI {
		add("copilot", result.CopilotRegion)
	}
	if result.Netflix {
		add("netflix", result.NetflixRegion)
	}
	add("tiktok", result.TikTok)
	if result.Spotify {
		add("spotify", result.SpotifyRegion)
	}
	// Disney GraphQL 可以在订阅地区不支持时仍返回真实 location.countryCode。
	add("disney", result.DisneyRegion)
	if result.MuseStatus == "Yes" {
		add("muse", result.MuseRegion)
	}
	add("isp_api", ispRegion)
	return sources
}

func inferIndependentPlatformRegionWithISP(result Result, ispRegion string) string {
	sources := independentPlatformRegionSources(result, ispRegion)
	counts := make(map[string]int, len(sources))
	for _, region := range sources {
		counts[region]++
	}
	bestRegion, bestCount, secondCount := "", 0, 0
	for region, count := range counts {
		switch {
		case count > bestCount:
			secondCount = bestCount
			bestRegion, bestCount = region, count
		case count > secondCount:
			secondCount = count
		}
	}
	// 至少两个独立来源组同意，并且必须超过所有有效来源的一半。
	// 仅仅领先第二名不等于严格多数，例如 4 组来源中 2:1:1 不能自动改写 IP 国家。
	if bestCount < 2 || bestCount <= secondCount || bestCount*2 <= len(sources) {
		return ""
	}
	return bestRegion
}

func hasIndependentRegionConflict(sources map[string]string) bool {
	first := ""
	for _, region := range sources {
		if first == "" {
			first = region
			continue
		}
		if region != first {
			return true
		}
	}
	return false
}

// updateCountryCodeTag 更新 IP 真实国家段与 Cloudflare 地区段，同时保留现有 CF 节点类型标记。
func updateCountryCodeTag(countryCodeTag, actualRegion, cfRegion string, badCFOverturned ...bool) string {
	actualRegion = strings.ToUpper(strings.TrimSpace(actualRegion))
	cfRegion = strings.ToUpper(strings.TrimSpace(cfRegion))
	if len(countryCodeTag) < 2 || !isValidRegionCode(actualRegion) {
		return countryCodeTag
	}
	oldActual := strings.ToUpper(countryCodeTag[:2])
	tail := countryCodeTag[2:]

	// 保留 GetAnalyzed 给出的节点类型：BadCFNode (⁻¹) 和 NodeWithoutCF (²)
	// 不能因为某个被测网站使用 Cloudflare，就被改写成 CF 节点 (¹)。
	if strings.HasPrefix(tail, "⁻¹") {
		// GPT 与 Claude 两个独立 Cloudflare 服务都已实际可达，可推翻此前一次性 CF 连通性失败。
		if len(badCFOverturned) > 0 && badCFOverturned[0] {
			if isValidRegionCode(cfRegion) {
				if cfRegion == actualRegion {
					return actualRegion + "¹⁺"
				}
				return actualRegion + "¹-" + cfRegion + "⁰"
			}
			return actualRegion + "¹"
		}
		return actualRegion + "⁻¹"
	}
	if strings.HasPrefix(tail, "²") {
		return actualRegion + "²"
	}
	if !strings.HasPrefix(tail, "¹") {
		return actualRegion + tail
	}

	if isValidRegionCode(cfRegion) {
		if cfRegion == actualRegion {
			return actualRegion + "¹⁺"
		}
		return actualRegion + "¹-" + cfRegion + "⁰"
	}
	if oldActual == actualRegion {
		return countryCodeTag
	}
	if match := reCountryTagCFRegion.FindStringSubmatch(tail); len(match) > 1 {
		return actualRegion + "¹-" + match[1] + "⁰"
	}
	if strings.Contains(tail, "¹⁺") {
		// 旧标记表示 CF 与旧 IP 国家相同；国家段被独立来源纠正后，旧国家转为 CF 后缀。
		return actualRegion + "¹-" + oldActual + "⁰"
	}
	return actualRegion + "¹"
}

// reconcileIPLocation 对照平台地区与 IP 定位。兼容旧调用点；无 ISP API Key 时只使用媒体来源。
func reconcileIPLocation(result *Result) {
	reconcileIPLocationWithISP(result, "")
}

// reconcileIPLocationWithISP 在所有媒体检测结束后进行最后一次地区核验。
// 无初始 IP 地区时，至少两个独立媒体/ISP 来源组一致即可补齐国家码；没有足够证据则保持空白。
func reconcileIPLocationWithISP(result *Result, ispRegion string) {
	if result == nil {
		return
	}
	if ispRegion == "" {
		ispRegion = result.IPDiagnostics.ISPRegion
	}
	inferredRegion := inferIndependentPlatformRegionWithISP(*result, ispRegion)
	cfRegion := cloudflareRegion(*result)
	openAIAndClaudeOK := (result.Openai || result.OpenaiWeb) && result.Claude

	// Local ISP 不是国家码：没有足够独立来源时保留；有跨平台共识时允许补齐真实国家。
	if strings.EqualFold(strings.TrimSpace(result.CountryCodeTag), "Local ISP") && inferredRegion == "" {
		return
	}

	mediaSources := independentPlatformRegionSources(*result, ispRegion)
	resolutionSource := "cross-platform-media-consensus"
	if strings.EqualFold(mediaSources["isp_api"], inferredRegion) && isValidRegionCode(inferredRegion) {
		resolutionSource = "cross-platform-media+isp-consensus"
	}

	if len(result.CountryCodeTag) < 2 || !isValidRegionCode(result.CountryCodeTag[:2]) {
		if inferredRegion == "" {
			return
		}
		country := countries.ByName(inferredRegion)
		if country != countries.Unknown {
			result.Country = country.String()
		}
		// IPInfo 已取得公网 IP 时，可以依据 CheckCDN 结果恢复节点类型；没有 IP 时只补国家码。
		tag := inferredRegion
		if result.IPDiagnostics.IP != "" {
			if result.IPDiagnostics.IsCDN {
				tag += "¹"
				if isValidRegionCode(cfRegion) {
					if cfRegion == inferredRegion {
						tag = inferredRegion + "¹⁺"
					} else {
						tag = inferredRegion + "¹-" + cfRegion + "⁰"
					}
				}
			} else {
				tag += "²"
			}
		}
		result.CountryCodeTag = tag
		result.IPDiagnostics.CountryResolutionSource = resolutionSource
		return
	}

	currentTag := result.CountryCodeTag
	currentRegion := strings.ToUpper(result.CountryCodeTag[:2])
	if inferredRegion != "" && (inferredRegion != currentRegion || result.Country == "") {
		country := countries.ByName(inferredRegion)
		if country != countries.Unknown {
			result.Country = country.String()
		}
	}
	if inferredRegion != "" {
		result.CountryCodeTag = updateCountryCodeTag(result.CountryCodeTag, inferredRegion, cfRegion, openAIAndClaudeOK)
		if !strings.EqualFold(currentRegion, inferredRegion) || currentTag != result.CountryCodeTag {
			result.IPDiagnostics.CountryResolutionSource = resolutionSource
		}
	} else if cfRegion != "" {
		// 只有 Cloudflare 位置证据时，只更新 CDN 后缀，不覆盖 IP 地理库的真实国家段。
		result.CountryCodeTag = updateCountryCodeTag(result.CountryCodeTag, currentRegion, cfRegion, openAIAndClaudeOK)
	} else if openAIAndClaudeOK && strings.HasPrefix(result.CountryCodeTag[2:], "⁻¹") {
		// 即使没有 Trace 国家码，双平台成功也足以撤销旧的 BadCFNode 类型结论。
		result.CountryCodeTag = updateCountryCodeTag(result.CountryCodeTag, currentRegion, "", true)
	}
}

// countryFlagCode 优先从国家标签提取 ISO alpha-2；缺失时再从显示名称推导旗帜代码。
func countryFlagCode(countryName, countryCodeTag string) string {
	// 国旗使用独立 ISO alpha-2 参数，显示名称继续保留 Japan / United States 等原值。
	if len(countryCodeTag) >= 2 {
		code := strings.ToUpper(countryCodeTag[:2])
		if isValidRegionCode(code) && countries.ByName(code) != countries.Unknown {
			return code
		}
	}
	country := countries.ByName(strings.TrimSpace(countryName))
	if country != countries.Unknown {
		return country.Alpha2()
	}
	return ""
}

func cloudflareTraceIP(result Result) (ip string, source string, conflict bool) {
	// 有两个独立 Cloudflare 主机返回同一个 IP 时才确认候选；单个 trace 也可在没有冲突时作为回退。
	// 使用固定顺序，避免 map 遍历导致诊断来源在 chatgpt/claude 之间随机变化。
	values := []struct {
		name string
		ip   string
	}{
		{name: "chatgpt", ip: result.OpenaiTraceIP},
		{name: "claude", ip: result.ClaudeTraceIP},
	}
	unique := make(map[string]struct{}, 2)
	var sources []string
	for _, item := range values {
		value := strings.TrimSpace(item.ip)
		parsed := net.ParseIP(value)
		if parsed == nil || !parsed.IsGlobalUnicast() || parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsLinkLocalUnicast() || parsed.IsUnspecified() {
			continue
		}
		normalized := parsed.String()
		unique[normalized] = struct{}{}
		sources = append(sources, item.name)
	}
	if len(unique) == 0 {
		return "", "", false
	}
	if len(unique) > 1 {
		return "", strings.Join(sources, "+"), true
	}
	for value := range unique {
		return value, strings.Join(sources, "+"), false
	}
	return "", "", false
}

func proxyName(proxy map[string]any) string {
	if proxy == nil {
		return ""
	}
	name, _ := proxy["name"].(string)
	return name
}

// mediaRetry 只在瞬时网络故障时重试；节点级失败不再逐平台写调试日志。
func mediaRetry(ctx context.Context, fn func() error) error {
	return withRetry(ctx, fn)
}

// mediaCheck 根据平台类型分发到相应的检测函数。
func checkOnePlatform(job *ProxyJob, plat string, mediaClient *http.Client, db *maxminddb.Reader, ctx context.Context) {
	switch plat {
	case "x":
		var ok bool
		err := mediaRetry(ctx, func() error {
			var e error
			ok, e = platform.CheckXWithContext(ctx, mediaClient)
			return e
		})
		job.Result.X = err == nil && ok
	case "openai":
		var cookiesOK, clientOK bool
		err := mediaRetry(ctx, func() error {
			var e error
			cookiesOK, clientOK, e = platform.CheckOpenAI(mediaClient)
			return e
		})
		if err != nil {
			break
		}
		job.Result.Openai = cookiesOK && clientOK
		job.Result.OpenaiWeb = cookiesOK != clientOK
		if cookiesOK || clientOK {
			// ChatGPT 与 Claude 一样使用 Cloudflare；只有入口已有正向证据时，
			// 才读取自身的 /cdn-cgi/trace，并同时保留 loc 与 ip。
			if trace, traceErr := platform.CheckOpenAITrace(mediaClient); traceErr == nil {
				job.Result.OpenaiRegion = trace.Region
				job.Result.OpenaiTraceIP = trace.IP
			}
		}
	case "copilot":
		var result platform.CopilotResult
		err := mediaRetry(ctx, func() error {
			var e error
			result, e = platform.CheckCopilotDetailed(mediaClient)
			return e
		})
		if err == nil {
			job.Result.Copilot = result.HomeOK
			job.Result.CopilotAPI = result.APIOK
			job.Result.CopilotRegion = result.Region
		}
	case "netflix":
		var result *platform.NetflixResult
		err := mediaRetry(ctx, func() error {
			var e error
			result, e = platform.CheckNetflixDetailed(mediaClient)
			return e
		})
		if err == nil && result != nil {
			job.Result.Netflix = result.RegionalCatalog
			job.Result.NetflixOriginal = result.OriginalAvailable
			job.Result.NetflixRegion = result.Region
		}
	case "disney":
		var result *platform.DisneyResult
		err := mediaRetry(ctx, func() error {
			var e error
			result, e = platform.CheckDisneyDetailed(mediaClient)
			return e
		})
		if err == nil && result != nil {
			job.Result.Disney = result.Unlocked
			job.Result.DisneyUnsupported = result.Unsupported
			job.Result.DisneyBanned = result.Banned
			job.Result.DisneyRegion = result.Region
		}
	case "youtube":
		var result platform.YouTubeResult
		err := mediaRetry(ctx, func() error {
			var e error
			result, e = platform.CheckYoutubeDetailed(mediaClient)
			return e
		})
		if err == nil {
			job.Result.YoutubePageRegion = result.Region
			job.Result.YoutubeCNMarked = result.CNMarked
			job.Result.YoutubePremiumUnsupported = result.Unsupported && !result.CNMarked
			job.Result.YoutubeNeedsPolicy = result.NeedPolicyLookup
			switch {
			case result.CNMarked:
				job.Result.Youtube = "CNˣ"
				// 命中 YouTube 专属 CN 信号后直接保留 YT-CNˣ；不为 YouTube 单独查询政策页。
				// 如果 Gemini 同时触发 /sorry/，Gemini 分支仍会请求一次共享政策页。
			case result.NeedPolicyLookup && result.Unsupported:
				// 页面可访问、Premium 明确不可用，但未命中 CN 快速信号：先只保留 ˣ，
				// 地区等待匿名 Google 政策页确认，避免把页面可能被伪装的国家码写入标签。
				job.Result.Youtube = "ˣ"
				job.Result.GooglePolicyNeeded = true
			case result.Region == "CN":
				job.Result.Youtube = "CN"
				job.Result.GooglePolicyNeeded = result.NeedPolicyLookup
			case result.Premium && len(result.Region) == 2:
				job.Result.Youtube = result.Region
			case result.Unsupported && len(result.Region) == 2:
				job.Result.Youtube = result.Region + "ˣ"
			}
			if result.NeedPolicyLookup && !result.CNMarked {
				job.Result.GooglePolicyNeeded = true
			}
		}
	case "gemini":
		var status platform.GeminiStatus
		err := mediaRetry(ctx, func() error {
			var e error
			status, e = platform.CheckGemini(mediaClient)
			return e
		})

		switch {
		case err == nil && status.Region != "":
			job.Result.Gemini = status
		case errors.Is(err, platform.ErrGeminiBotDetected):
			// 与 YouTube Premium 异常共用一次匿名 Google 政策页请求，避免同一节点重复探测。
			job.Result.GeminiNeedsPolicy = true
			job.Result.GooglePolicyNeeded = true
		}
	case "tiktok":
		var region string
		_ = mediaRetry(ctx, func() error {
			var e error
			region, e = platform.CheckTikTok(mediaClient)
			return e
		})
		job.Result.TikTok = region
	case "claude":
		var supported bool
		var trace platform.CloudflareTraceInfo
		err := mediaRetry(ctx, func() error {
			var e error
			supported, trace, e = platform.CheckClaudeTrace(mediaClient)
			return e
		})
		if err == nil {
			job.Result.Claude = supported
			job.Result.ClaudeRegion = trace.Region
			job.Result.ClaudeRegionUnconfirmed = trace.RegionUnconfirmed
			job.Result.ClaudeTraceIP = trace.IP
		}
	case "muse":
		var status, region string
		err := mediaRetry(ctx, func() error {
			var e error
			status, region, e = platform.CheckMuseAI(mediaClient)
			return e
		})
		if err == nil {
			job.Result.MuseStatus = status
			job.Result.MuseRegion = region
		}
	case "spotify":
		var ok bool
		var region string
		err := mediaRetry(ctx, func() error {
			var e error
			ok, region, e = platform.CheckSpotify(mediaClient)
			return e
		})
		if err == nil && ok {
			job.Result.Spotify = true
			job.Result.SpotifyRegion = region
		}
	case "iprisk":
		// 如果已有 IP，就直接用，不再调用 GetProxyCountry
		if job.Result.IP == "" {
			country, ip, countryCodeTag, ispTag, diag, _ := proxyutils.GetProxyCountryDetailed(mediaClient, db, ctx, job.CfLoc, job.CfIP)
			job.Result.IPDiagnostics = diag
			if ip == "" && country == "" {
				break
			}
			job.Result.IP = ip
			job.Result.Country = country
			job.Result.CountryCodeTag = countryCodeTag
			job.Result.ISPTag = ispTag
		}
		var risk string
		err := mediaRetry(ctx, func() error {
			var e error
			risk, e = platform.CheckIPRisk(mediaClient, job.Result.IP, config.GlobalConfig.IPRiskAPIKeyIPQualityScore, config.GlobalConfig.IPRiskAPIKeyAbuseIPDB)
			return e
		})
		if err == nil {
			job.Result.IPRisk = risk
		} else {
			slog.Debug("查询IP风险失败", "error", err)
		}
	}

}

// splitTagSegments 按 '|' 分段，但保持闭合的 [...]（例如 [广播|机房]）不被拆开
func splitTagSegments(s string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			if closeIdx := strings.IndexByte(s[i+1:], ']'); closeIdx >= 0 {
				i += closeIdx + 1
			}
		case '|':
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// stripTrailingGeneratedTags 从节点名称末尾逐段剥离由本工具追加的标签（速度/媒体/ISP/sub_tag），
// 遇到非生成标签（例如节点原名自带的 "HK 01 | IPLC"）立即停止，防止误删原名。
func stripTrailingGeneratedTags(name string, currentSubTag string, knownTags map[string]struct{}) string {
	parts := splitTagSegments(name)
	for len(parts) > 1 {
		seg := strings.TrimSpace(parts[len(parts)-1])
		isGenerated := seg == "LastResult" ||
			seg == "History" ||
			(currentSubTag != "" && seg == currentSubTag) ||
			reSegSpeedTag.MatchString(seg) ||
			reSegMediaTag.MatchString(seg) ||
			reSegIPRiskTag.MatchString(seg) ||
			reSegISPTag.MatchString(seg)
		if !isGenerated && knownTags != nil {
			_, isGenerated = knownTags[seg]
		}
		if !isGenerated {
			break
		}
		parts = parts[:len(parts)-1]
	}
	return strings.TrimSpace(strings.Join(parts, "|"))
}

// claudeMediaTag 生成 Claude 标签；非封锁但未列入官方支持清单的地区使用 ˀ 推定角标。
func claudeMediaTag(res Result) string {
	if !res.Claude {
		return ""
	}
	tag := "CL"
	if res.ClaudeRegionUnconfirmed {
		tag += "ˀ"
	}
	if res.ClaudeRegion != "" && !sameNodeRegion(res.CountryCodeTag, res.ClaudeRegion) {
		tag += "-" + strings.ToUpper(res.ClaudeRegion)
	}
	return tag
}

// sameNodeRegion 比较平台地区与 CountryCodeTag 中的节点实际地区码。
// CountryCodeTag 可能包含 HK¹⁺、HK¹-US⁰ 等标记，实际地区码始终位于前两位。
func sameNodeRegion(countryCodeTag, region string) bool {
	return len(countryCodeTag) >= 2 && strings.EqualFold(countryCodeTag[:2], region)
}

// hasConfiguredISPAPIKey 判断 ISP API Key 是否足以触发最后一次 IP 定位补齐。
func hasConfiguredISPAPIKey() bool {
	c := config.GlobalConfig
	return c.ISPCheck && (strings.TrimSpace(c.ISPCheckAPIKeyIPAPI) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyProxyCheck) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyIPLocate) != "" ||
		strings.TrimSpace(c.ISPCheckAPIKeyIPData) != "")
}

// updateProxyName 更新代理名称
func (pc *ProxyChecker) updateProxyName(res *Result, httpClient *ProxyClient, speed int, db *maxminddb.Reader, cfLoc string, cfIP string, jctx context.Context) {
	originName, _ := res.Proxy["name"].(string)
	subTag, _ := res.Proxy["sub_tag"].(string)

	// 媒体检测完成后，如果此前没有 IP 定位结果，且媒体独立来源已形成共识或配置了 ISP API Key，
	// 最后补做一次 IP/ISP 查询。避免仅有单一媒体信号时为每个节点增加 GeoIP 请求。
	mediaConsensus := inferIndependentPlatformRegionWithISP(*res, "")
	if (res.Country == "" || res.CountryCodeTag == "") && !res.IPDiagnostics.Attempted &&
		(mediaConsensus != "" || hasConfiguredISPAPIKey()) {
		locTimeout := config.GlobalConfig.MediaCheckTimeout
		if locTimeout <= 0 {
			locTimeout = 10
		}
		lookupClient := &http.Client{Transport: httpClient.Transport, Timeout: time.Duration(locTimeout) * time.Second}
		country, ip, countryCodeTag, ispTag, diag, _ := proxyutils.GetProxyCountryDetailed(lookupClient, db, jctx, cfLoc, cfIP)
		res.Country, res.IP, res.CountryCodeTag, res.ISPTag, res.IPDiagnostics = country, ip, countryCodeTag, ispTag, diag
	}

	// 如果 IP/Geo API 没能拿到公网 IP，优先复用 GPT/Claude 已经成功请求的 Cloudflare Trace IP。
	// 两个 Trace 返回不同 IP 时不猜测，保留未知状态供诊断。
	if res.IP == "" {
		if traceIP, traceSource, traceIPConflict := cloudflareTraceIP(*res); !traceIPConflict && traceIP != "" {
			// Trace 的 ip= 是 Cloudflare 实际看到的客户端公网 IP；即使 GeoIP 查询失败，也先保留这个已验证 IP。
			res.IP = traceIP
			res.IPDiagnostics.Attempted = true
			res.IPDiagnostics.Method = "cloudflare-trace-ip-only"
			res.IPDiagnostics.IP = traceIP
			res.IPDiagnostics.CFTraceIP = traceIP
			// Trace IP 是位置回退证据，不属于 IPAPI；真实来源由 trace_ip_source 与 fallback 字段记录。
			traceRegion := cloudflareRegion(*res)
			traceClient := &http.Client{Transport: httpClient.Transport, Timeout: 5 * time.Second}
			country, ip, tag, ispTag, traceDiag, traceErr := proxyutils.GetProxyCountryFromTraceIP(traceClient, db, traceIP, traceRegion, traceSource)
			mergeProxyCountryDiagnostics(&res.IPDiagnostics, traceDiag)
			if ip != "" {
				res.IP = ip
				res.IPDiagnostics.IP = ip
			}
			if traceErr == nil && country != "" {
				res.Country = country
				res.CountryCodeTag = tag
			}
			if ispTag != "" {
				res.ISPTag = ispTag
			}
		} else if traceIPConflict {
			logTraceIPConflictSkipped(res)
		}
	}

	// 以节点IP查询位置重命名（如果开启）
	if config.GlobalConfig.RenameNode {
		if res.Country == "" {
			// 如果 IP Risk 阶段没有查询过位置（或用户只启用了重命名），在全部媒体结果就绪后查询一次。
			if !res.IPDiagnostics.Attempted {
				locTimeout := config.GlobalConfig.MediaCheckTimeout
				if locTimeout <= 0 {
					locTimeout = 10
				}
				renameClient := &http.Client{
					Transport: httpClient.Transport,
					Timeout:   time.Duration(locTimeout) * time.Second,
				}

				country, ip, countryCodeTag, ispTag, diag, _ := proxyutils.GetProxyCountryDetailed(renameClient, db, jctx, cfLoc, cfIP)
				res.Country = country
				res.IP = ip
				res.CountryCodeTag = countryCodeTag
				res.ISPTag = ispTag
				res.IPDiagnostics = diag
			}
		}
		beforeTag := res.CountryCodeTag
		reconcileIPLocationWithISP(res, res.IPDiagnostics.ISPRegion)
		logIPLocationDiscrepancy(res, beforeTag)
		if res.Country != "" {
			flagCode := countryFlagCode(res.Country, res.CountryCodeTag)
			res.Proxy["name"] = config.GlobalConfig.NodePrefix + proxyutils.RenameWithFlagCode(res.Country, flagCode, res.CountryCodeTag)
		} else {
			// 先清干净尾部旧标签，再剥掉可能多次残留的 NodePrefix 和 🏴‍☠_N 前缀
			cleaned := stripTrailingGeneratedTags(originName, subTag, pc.knownSubTags)
			for {
				prev := cleaned
				if config.GlobalConfig.NodePrefix != "" {
					cleaned = strings.TrimPrefix(cleaned, config.GlobalConfig.NodePrefix)
				}
				cleaned = reOldPiratePrefix.ReplaceAllString(cleaned, "")
				cleaned = strings.TrimLeft(cleaned, "_")
				if cleaned == prev {
					break
				}
			}
			cleaned = strings.TrimSpace(cleaned)

			flagCode := countryFlagCode(res.Country, res.CountryCodeTag)
			newPrefix := config.GlobalConfig.NodePrefix + proxyutils.RenameWithFlagCode(res.Country, flagCode, res.CountryCodeTag)
			if cleaned != "" {
				res.Proxy["name"] = newPrefix + "_" + cleaned
			} else {
				res.Proxy["name"] = newPrefix
			}
		}
	} else {
		beforeTag := res.CountryCodeTag
		reconcileIPLocationWithISP(res, res.IPDiagnostics.ISPRegion)
		logIPLocationDiscrepancy(res, beforeTag)
	}

	name, _ := res.Proxy["name"].(string)
	name = strings.TrimSpace(name)

	// 未开启节点重命名，或位置获取失败保留了原名时，统一清理尾部旧 tag
	if !config.GlobalConfig.RenameNode || res.Country == "" {
		name = stripTrailingGeneratedTags(name, subTag, pc.knownSubTags)
	}

	var tags []string
	// 速度标签
	if config.GlobalConfig.SpeedTestURL != "" && speed > 0 {
		var speedStr string
		if speed < 100 {
			speedStr = strconv.Itoa(speed) + "KB/s"
		} else {
			speedStr = strconv.FormatFloat(float64(speed)/1024, 'f', 1, 64) + "MB/s"
		}

		tags = append(tags, speedStr)
	}

	// 平台标签（按用户配置顺序）
	for _, plat := range config.GlobalConfig.Platforms {
		switch plat {
		case "openai":
			tag := ""
			if res.Openai {
				tag = "GPT⁺"
			} else if res.OpenaiWeb {
				tag = "GPT"
			}
			if tag != "" {
				if res.OpenaiRegion != "" && !sameNodeRegion(res.CountryCodeTag, res.OpenaiRegion) {
					tag += "-" + res.OpenaiRegion
				}
				tags = append(tags, tag)
			}
		case "copilot":
			if res.Copilot && res.CopilotAPI {
				tags = append(tags, "CP")
			} else if res.Copilot {
				tags = append(tags, "CP⁻")
			}
		case "x":
			if res.X {
				tags = append(tags, "X")
			}
		case "netflix":
			if res.Netflix {
				tags = append(tags, "NF")
			}
		case "disney":
			if res.Disney {
				tags = append(tags, "D+")
			}
		case "claude":
			if tag := claudeMediaTag(*res); tag != "" {
				tags = append(tags, tag)
			}
		case "muse":
			if res.MuseStatus == "Yes" {
				tags = append(tags, "MU")
			}
		case "spotify":
			if res.Spotify {
				tag := "SP"
				if res.SpotifyRegion != "" && !sameNodeRegion(res.CountryCodeTag, res.SpotifyRegion) {
					tag += "-" + res.SpotifyRegion
				}
				tags = append(tags, tag)
			}
		case "youtube":
			yt := res.Youtube
			if yt != "" {
				cnMarked := strings.HasSuffix(yt, "ˣ")
				// 兼容清理旧节点名中的 ⁻，新标签统一使用 ˣ 表示 Premium 不可用。
				noPremium := strings.HasSuffix(yt, "ˣ") || strings.HasSuffix(yt, "⁻")
				region := strings.TrimSuffix(strings.TrimSuffix(yt, "⁻"), "ˣ")

				tag := "YT"
				if region == "CN" {
					tag = "YT-CN"
				} else if region != "" && !sameNodeRegion(res.CountryCodeTag, region) {
					tag += "-" + region
				}
				if cnMarked || noPremium {
					tag += "ˣ"
				}
				tags = append(tags, tag)
			}
		case "gemini":
			g := res.Gemini
			if g.Region == "" {
				break
			}
			switch g.Access {
			case platform.AccessBlocked:
				// 明确封锁，不生成标签
			case platform.AccessNormal, platform.AccessRegionOnly:
				tag := "GM"
				if g.IsEU {
					tag = "GM⁻"
				}
				if g.Access == platform.AccessRegionOnly {
					tag += "ˀ"
				}
				if !sameNodeRegion(res.CountryCodeTag, g.Region) {
					tag = tag + "-" + g.Region
				}
				tags = append(tags, tag)
			}
		case "iprisk":
			if res.IPRisk != "" {
				tags = append(tags, res.IPRisk)
			}
		case "tiktok":
			if res.TikTok != "" {
				if !sameNodeRegion(res.CountryCodeTag, res.TikTok) {
					tags = append(tags, "TK-"+res.TikTok)
				} else {
					tags = append(tags, "TK")
				}
			}
		}
	}

	if subTag != "" {
		tags = append(tags, subTag)
	}

	// 运营商标签
	if config.GlobalConfig.ISPCheck {
		if res.ISPTag != "" {
			tags = append(tags, res.ISPTag)
		}
	}

	// 将所有标记添加到名称中
	if len(tags) > 0 {
		name += "|" + strings.Join(tags, "|")
	}

	res.Proxy["name"] = name
}

type ProxyClient struct {
	*http.Client
	baseTransport *http.Transport
	BytesRead     atomic.Uint64
	BytesWritten  atomic.Uint64
	ctx           context.Context
	cancel        context.CancelFunc
	mProxy        constant.Proxy

	// conns 记录该客户端建立的所有底层连接。
	// CloseIdleConnections 只能关闭「空闲」连接，仍在使用/被遗弃的连接会一直挂着
	// （表现为连接数居高不下、路由器连接表被占满），因此 Close 时统一强制关闭。
	conns sync.Map // map[*countingConn]struct{}
}

// CreateClient 创建独立的代理客户端
func CreateClient(mapping map[string]any) (client *ProxyClient) {
	// 捕获 panic，防止由于底层库解析畸形节点导致整个程序崩溃
	defer func() {
		if r := recover(); r != nil {
			name, _ := mapping["name"].(string)
			slog.Debug("底层mihomo创建代理Client时发生Panic，已自动丢弃该畸形节点", "name", name, "panic", r)
			client = nil // 发生panic时，向外层返回 nil
		}
	}()

	pc := &ProxyClient{}

	var err error

	// 解析代理
	pc.mProxy, err = adapter.ParseProxy(mapping)
	if err != nil {
		slog.Debug("底层mihomo创建代理Client失败", "error", err)
		return nil
	}

	// 初始化全局控制 Context
	pc.ctx, pc.cancel = context.WithCancel(context.Background())
	// 捕获 ctx 用于闭包，防止 pc 指针后续变化（防御性，避免某次测试出现的nil指针错误）
	clientCtx := pc.ctx

	networkLimitDefault := true

	baseTransport := &http.Transport{
		DialContext: func(reqCtx context.Context, network, addr string) (net.Conn, error) {
			// 基于请求的 ctx 创建合并 ctx
			mergedCtx, mergedCancel := context.WithCancel(reqCtx)

			// 使用 context.AfterFunc 监听全局 clientCtx
			// 当 clientCtx (ProxyClient) 被关闭时，立即调用 mergedCancel
			stop := context.AfterFunc(clientCtx, func() {
				mergedCancel()
			})

			// 资源清理
			// 无论拨号成功还是失败，函数返回时：
			// 1. mergedCancel(): 释放 mergedCtx 资源
			// 2. stop(): 注销监听器（cancel 幂等，顺序无实际影响）
			defer mergedCancel()
			defer stop()

			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var u16Port uint16
			if port, err := strconv.ParseUint(portStr, 10, 16); err == nil {
				u16Port = uint16(port)
			}

			// 使用合并后的 ctx 进行拨号
			rawConn, err := pc.mProxy.DialContext(mergedCtx, &constant.Metadata{
				Host:    host,
				DstPort: u16Port,
			})
			if err != nil {
				return nil, err
			}

			cc := &countingConn{
				Conn:         rawConn,
				readCounter:  &pc.BytesRead,
				writeCounter: &pc.BytesWritten,
				networkLimit: networkLimitDefault,
			}
			cc.onClose = func() { pc.conns.Delete(cc) }
			pc.conns.Store(cc, struct{}{})

			// 拨号期间客户端已被关闭：立即回收，避免 Close 之后才建立成功的连接泄漏
			if clientCtx.Err() != nil {
				_ = cc.Close()
				return nil, clientCtx.Err()
			}
			return cc, nil
		},
		ForceAttemptHTTP2:   true, // 强制尝试 HTTP/2 协议
		DisableKeepAlives:   false,
		Proxy:               nil,
		IdleConnTimeout:     5 * time.Second,
		MaxIdleConnsPerHost: 5,
	}

	pc.baseTransport = baseTransport
	pc.Client = &http.Client{
		Timeout:   time.Duration(config.GlobalConfig.Timeout) * time.Millisecond,
		Transport: baseTransport,
	}

	// xhttp/splithttp 禁用外层 H2：防止双层 H2 冲突导致 DATA after END_STREAM
	if network, ok := mapping["network"].(string); ok &&
		(network == "xhttp" || network == "splithttp") {
		baseTransport.ForceAttemptHTTP2 = false
	}

	return pc
}

// Close 关闭客户端，释放所有资源
func (pc *ProxyClient) Close() {
	// 防御性检查：防止对 nil 指针调用 Close
	if pc == nil {
		return
	}

	// 发送取消信号
	// 这会立即触发 CreateClient 中 context.AfterFunc 注册的回调，
	// 从而中断所有正在进行的 Dial 过程。
	if pc.cancel != nil {
		pc.cancel()
	}

	// 强制关闭所有仍未关闭的底层连接（sync.Map 允许在 Range 中删除）
	pc.conns.Range(func(k, _ any) bool {
		if cc, ok := k.(*countingConn); ok {
			_ = cc.Close()
		}
		return true
	})

	// 关闭mihomo代理实例
	if pc.mProxy != nil {
		if err := pc.mProxy.Close(); err != nil {
			slog.Error("关闭代理实例失败", "err", err)
		}
	}

	// 关闭 HTTP 连接池
	if pc.Client != nil {
		pc.CloseIdleConnections()
	}

	// 流量统计
	bytesRead := pc.BytesRead.Load()
	bytesWritten := pc.BytesWritten.Load()
	if bytesRead > 0 {
		DOWN.Add(bytesRead)
		TotalBytes.Add(bytesRead)
	}
	if bytesWritten > 0 {
		UP.Add(bytesWritten)
		TotalBytes.Add(bytesWritten)
	}
}

// countingConn 包裹 net.Conn，在网络连接层统计读/写字节数。
type countingConn struct {
	net.Conn
	readCounter  *atomic.Uint64
	writeCounter *atomic.Uint64
	networkLimit bool

	onClose   func() // 关闭时从 ProxyClient.conns 中注销
	closeOnce sync.Once
}

// Close 关闭连接并从所属客户端的连接表中注销（幂等）
func (c *countingConn) Close() error {
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.Conn.Close()
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.readCounter.Add(uint64(n))
		// 在连接层消耗 token
		if Bucket != nil && c.networkLimit {
			Bucket.Wait(int64(n))
		}
	}
	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.writeCounter.Add(uint64(n))
	}
	return n, err
}

// 工具函数
func (pc *ProxyChecker) incrementAvailable() {
	pc.available.Add(1)
	Available.Add(1)
}

// checkCtxDone 提供一个非阻塞的检查，判断上下文是否已结束或是否收到强制关闭信号。
func checkCtxDone(c context.Context) bool {
	if ForceClose.Load() {
		return true
	}
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

// isRetryable 判断错误是否值得重试（仅网络层瞬时故障）
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	// 明确不重试：context 被外部取消（超出全局限制等）
	if errors.Is(err, context.Canceled) {
		return false
	}
	// 重试：超时（含 mediaClient 自身的 Timeout）
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var httpErr *platform.RetryableHTTPError
	if errors.As(err, &httpErr) {
		return true
	}

	// 网络错误
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	// Mihomo 的部分代理层错误以普通字符串返回，不会暴露为 net.Error。
	// 将其明确的 429 视为临时限流，允许有限重试；403 仍不按地区拒绝处理。
	if strings.Contains(strings.ToLower(err.Error()), "err code: 429") {
		return true
	}

	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}

	if sysErr, ok := errors.AsType[*os.SyscallError](err); ok {
		switch {
		case errors.Is(sysErr.Err, syscall.ECONNRESET):
			return true

		case errors.Is(sysErr.Err, syscall.EPIPE):
			return true

		case errors.Is(sysErr.Err, syscall.ETIMEDOUT):
			return true
		}
	}

	return false
}

// withRetry 只在 isRetryable 时重试，否则直接返回
func withRetry(ctx context.Context, fn func() error) error {
	var err error
	for i := range MediaCheckMaxRetries {
		if i > 0 {
			// 指数退避，但不超过全局 timeout
			// 指数退避 + 随机抖动，避免大量任务同一时刻重试
			wait := time.Duration(i*i)*200*time.Millisecond + time.Duration(rand.Int64N(int64(300*time.Millisecond)))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		err = fn()
		if !isRetryable(err) {
			return err // 成功 or 明确失败，不重试
		}
	}
	return err
}

// checkJobLocation 获取节点归属地并进行地区过滤。
// 通过过滤后将归属地信息写入 job.Result，返回 false 表示节点未通过过滤。
func (job *ProxyJob) checkJobLocation(db *maxminddb.Reader, ctx context.Context) bool {
	filterLocs := config.GlobalConfig.NodeLoc
	if len(filterLocs) == 0 {
		return true
	}

	locTimeout := config.GlobalConfig.MediaCheckTimeout
	if locTimeout <= 0 {
		locTimeout = 10
	}
	locClient := &http.Client{
		Transport: job.Client.Transport,
		Timeout:   time.Duration(locTimeout) * time.Second,
	}

	country, ip, countryCodeTag, ispTag, diag, err := proxyutils.GetProxyCountryDetailed(locClient, db, ctx, job.CfLoc, job.CfIP)
	if err != nil || country == "" {
		return false
	}

	if !containsLocation(filterLocs, country) {
		return false
	}

	job.Result.IP = ip
	job.Result.Country = country
	job.Result.ISPTag = ispTag
	job.Result.CountryCodeTag = countryCodeTag
	job.Result.IPDiagnostics = diag
	return true
}

func containsLocation(filterLocs []string, country string) bool {
	return lo.ContainsBy(filterLocs, func(loc string) bool {
		return strings.EqualFold(loc, country)
	})
}

// extractScore 安全提取 history_score，兼容 goccy/go-yaml 反序列化的 uint64/int64 及其他数值类型
func extractScore(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		return int(n), true
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case uint:
		return int(n), true
	case int32:
		return int(n), true
	case uint32:
		return int(n), true
	default:
		return 0, false
	}
}

// scoreAndRecycle 计算节点健康度分数。若分数 > 0，回收至 historyChan 以便后续统一排序保存。
func (pc *ProxyChecker) scoreAndRecycle(proxy map[string]any, state string, speed int, result *Result) {
	if proxy == nil {
		return
	}
	// 仅把本地 all.yaml / history.yaml 视为历史来源，外部订阅的 #History 或 /all.yaml#bbgo 失败时不入历史池
	urlStr, _ := proxy["sub_url"].(string)
	isHistory := proxyutils.IsLocalHistorySource(urlStr)

	// 如果是外部抓取来的节点，且本次检测失败，直接无视不记录入历史
	if !isHistory && state != "success" {
		return
	}

	// 提取当前分数，首次打分赋予初始值 10
	score := 10
	if scoreRaw, exists := proxy["history_score"]; exists {
		if parsed, ok := extractScore(scoreRaw); ok {
			score = parsed
		}
	}

	// 动态调整分值
	switch state {
	case "alive_fail":
		score -= 2 // 连通性彻底断开，重罚 (-2)
	case "speed_fail":
		score -= 1 // 速度不达标，轻罚 (-1)
	case "success":
		score += 1 // 存活奖励 (+1)
		// 速度奖励附加（speed 单位为 KB/s）
		if speed > 50*1024 { // > 50MB/s 额外 +2
			score += 2
		} else if speed > 20*1024 { // > 20MB/s 额外 +1
			score += 1
		}
		// 流媒体与AI高质量奖励附加
		if result != nil && (result.Openai || result.OpenaiWeb || result.Netflix || result.Disney || result.Gemini.Access == platform.AccessNormal) {
			score += 1
		}
	case "untested":
		// 未测试(例如达到上限提前终止或被地区强行过滤)，不增不减，保留原分数
	}

	// 锁定最高分限制
	if score > 20 {
		score = 20
	}

	// 如果扣除后大于 0 就能留在历史库中
	if score > 0 {
		// 克隆一份 map，避免后续 RenameDuplicateNodes 对 pc.results 的原地修改污染 HistoryPool
		// 按 CleanupMetadata 设计保留 sub_url、sub_tag 与 history_score
		cloned := maps.Clone(proxy)
		cloned["history_score"] = score
		// 历史记录文件中保留原始来源和标签
		// delete(cloned, "sub_url")
		// delete(cloned, "sub_tag")
		pc.historyChan <- cloned
	}
}
