package main

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed index.html
var indexHTML []byte

//go:embed icons
var iconsFS embed.FS

//go:embed vendor/chart.umd.js
var chartJS []byte

const dataDir = "data"

var logsDir = filepath.Join(dataDir, "logs")

var dateRegexp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// 下载中断哨兵错误（通过 context.WithCancelCause 传递精确中断原因）
var (
	errSlowSwitch = errors.New("slow source switch")
	errUserStop   = errors.New("download stopped")
	errReadStall  = errors.New("read stall timeout")
)

const (
	defaultReadStallTimeout = 30 * time.Second // 单次 Read 无数据超时，防黑洞连接永久阻塞
	maxZeroByteStalls       = 3                // 同源连续 0 字节僵死达此次数才标 failed
	defaultRetryAfter       = 5 * time.Minute  // HTTP 429 未提供 Retry-After 时的默认冷却时长
	minRetryAfter           = 30 * time.Second // 429 冷却下限，避免 0 值忙等重试
	maxRetryAfter           = 30 * time.Minute // 429 冷却上限，避免异常超大值长期锁死
	stallUIThreshold        = 15               // 连续 N 秒 0 Mbps 且处于下载中，对外提示停滞
)

// rateLimitError HTTP 429 限流错误，携带解析后的冷却时长
type rateLimitError struct {
	retryAfter time.Duration
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("HTTP 429 (冷却 %s)", formatDurationBrief(e.retryAfter))
}

// URL 状态常量
const (
	statusNormal  = "normal"
	statusSlow    = "slow"
	statusFailed  = "failed"
	statusUnknown = "unknown"
)

// 私有/保留地址 CIDR（预解析，避免运行时重复计算）
var (
	cidr10         = mustParseCIDR("10.0.0.0/8")
	cidr172        = mustParseCIDR("172.16.0.0/12")
	cidr192        = mustParseCIDR("192.168.0.0/16")
	cidr127        = mustParseCIDR("127.0.0.0/8")
	cidr169        = mustParseCIDR("169.254.0.0/16")
	cidrV6Loopback = mustParseCIDR("::1/128")
	cidrV6Private  = mustParseCIDR("fc00::/7")
	cidrV6Link     = mustParseCIDR("fe80::/10")
	privateCIDRs   = []*net.IPNet{cidr10, cidr172, cidr192, cidr127, cidr169, cidrV6Loopback, cidrV6Private, cidrV6Link}
)

func mustParseCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil { panic("invalid CIDR: " + s) }
	return n
}

// --- 数据结构 ---

// URLEntry 单个下载源条目，Status 随运行时与测试结果流转
//   normal  正常，一等候选
//   slow    运行中判定为低速，永久绕过（不参与慢切换候选），仅可被失败覆盖或手动恢复
//   failed  不可用，选源时跳过
//   unknown 新增/导入未测，等同 normal 参与选源
type URLEntry struct {
	URL      string `json:"url"`
	Status   string `json:"status"`
	Attempts int    `json:"attempts"`
}

// Config 应用配置，持久化至 config.json
type Config struct {
	SpeedLimitMbps       int        `json:"speed_limit_mbps"`
	MinSpeedMbps         int        `json:"min_speed_mbps"`          // 最低速率，0=关闭慢速切换
	SlowSwitchThreshold  int        `json:"slow_switch_threshold"`   // 低速秒数占比阈值 10-90，默认 60
	SlowSwitchMaxAttempts int       `json:"slow_switch_max_attempts"` // 慢切换最大尝试次数，默认 3
	DailyQuotaMinGB      int        `json:"daily_quota_min_gb"`
	DailyQuotaMaxGB      int        `json:"daily_quota_max_gb"`
	ScheduleStart        string     `json:"schedule_start"`
	ScheduleEnd          string     `json:"schedule_end"`
	SleepMinMinutes      int        `json:"sleep_min_minutes"`
	SleepMaxMinutes      int        `json:"sleep_max_minutes"`
	SleepDisabled        bool       `json:"sleep_disabled"`
	URLs                 []URLEntry `json:"urls"`
	AllowPublicAccess    bool       `json:"allow_public_access"`
}

// UnmarshalJSON 兼容旧版 block_public_access 字段与旧版 urls([]string) 格式
func (c *Config) UnmarshalJSON(data []byte) error {
	type Alias Config
	aux := &struct {
		BlockPublicAccess *bool     `json:"block_public_access"`
		URLs              []json.RawMessage `json:"urls"`
		*Alias
	}{Alias: (*Alias)(c)}
	if err := json.Unmarshal(data, aux); err != nil { return err }
	if aux.BlockPublicAccess != nil && !*aux.BlockPublicAccess { c.AllowPublicAccess = true }
	// urls 可能是旧版 []string 或新版 []URLEntry，逐个探测
	if aux.URLs != nil {
		entries := make([]URLEntry, 0, len(aux.URLs))
		for _, raw := range aux.URLs {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				entries = append(entries, URLEntry{URL: s, Status: statusUnknown})
				continue
			}
			var e URLEntry
			if json.Unmarshal(raw, &e) == nil { entries = append(entries, e) }
		}
		c.URLs = entries
	}
	return nil
}

// Stats 流量统计，持久化至 stats.json
type Stats struct {
	Daily        map[string]uint64 `json:"daily"`
	TodayBytes   uint64            `json:"today_bytes"`
	TodayDate    string            `json:"today_date"`
	TodayQuotaGB int               `json:"today_quota_gb"`
	Enabled      bool              `json:"enabled"`
}

// LogEntry 单条日志记录
type LogEntry struct {
	Time string `json:"time"`
	Msg  string `json:"msg"`
}

// App 应用核心结构体，管理配置、统计、日志及下载生命周期
type App struct {
	mu sync.Mutex

	config Config
	stats  Stats

	todayLogs     []LogEntry
	todayLogsDate string

	status       string
	speedMbps    float64
	speedHistory []float64
	startedAt    time.Time

	isRunning         atomic.Bool
	shouldStop        atomic.Bool
	bytesThisSecond   atomic.Uint64
	bytesAccumulator  atomic.Uint64
	currentSpeedLimit atomic.Int64

	// 慢速切换相关（mu 保护，除 shouldSwitch 为 atomic 供 doDownload 高频检测）
	currentURL            string
	currentURLStart       time.Time
	shouldSwitch          atomic.Bool // 判定器置位 → doDownload 中断切源
	sessionSlowTriggered  bool        // 本次下载期间是否触发过慢判定
	noCandidateNotified   bool        // 无候选日志去重

	// 进行中下载的取消控制与瞬态异常跟踪（mu 保护）
	downloadCancel   context.CancelCauseFunc // 中断当前 doDownload（停止/调度/限额/慢切换）
	urlCooldown      map[string]time.Time    // HTTP 429 源冷却截止时间（仅内存态，不写盘）
	zeroStallCounts  map[string]int          // 同源连续 0 字节僵死计数（仅内存态，成功或跨日清零）
	readStallTimeout time.Duration           // 读空闲超时；0 时取 defaultReadStallTimeout（供测试注入）

	// 持久化去重快照（mu 保护）：序列化结果与上次落盘一致时跳过写盘，消除无效写放大
	configSaved []byte
	statsSaved  []byte

	// 当日日志文件（mu 保护）：JSONL 追加写，惰性打开，日期切换/退出时关闭
	logFile *os.File
	logBuf  *bufio.Writer
	logEnc  *json.Encoder

	// 下载进度日志聚合（mu 保护）：同源连续完成的"下载完成"合并输出，避免高频小文件刷屏
	progress struct {
		url       string
		count     int
		bytes     uint64
		lastFlush time.Time
	}

	lastDNSSkipLog time.Time // "暂时无法解析域名"日志限频（mu 保护）
	lastLogFileErr time.Time // 日志文件错误限频（mu 保护）
}

// --- 持久化：配置 ---

// defaultConfig 返回出厂默认配置
func defaultConfig() Config {
	return Config{
		SpeedLimitMbps: 5, MinSpeedMbps: 0, SlowSwitchThreshold: 60, SlowSwitchMaxAttempts: 3,
		DailyQuotaMinGB: 150, DailyQuotaMaxGB: 200,
		ScheduleStart: "00:00", ScheduleEnd: "23:59",
		SleepMinMinutes: 10, SleepMaxMinutes: 20,
		AllowPublicAccess: false,
		URLs: []URLEntry{{URL: "http://updates-http.cdn-apple.com/2019WinterFCS/fullrestores/041-39257/32129B6C-292C-11E9-9E72-4511412B0A59/iPhone_4.7_12.1.4_16D57_Restore.ipsw", Status: statusUnknown}},
	}
}

// backupCorruptFile 把无法解析的持久化文件改名备份，避免回退默认值后被覆盖写盘丢失用户数据
func backupCorruptFile(path string) {
	bak := path + ".corrupt-" + time.Now().Format("20060102-150405")
	if err := os.Rename(path, bak); err != nil {
		log.Printf("损坏文件备份失败: %v", err)
		return
	}
	log.Printf("已备份损坏文件: %s", bak)
}

// loadConfig 从 config.json 加载配置，文件不存在或损坏时使用默认值（损坏文件先备份）
func (app *App) loadConfig() {
	data, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	if err == nil {
		if err := json.Unmarshal(data, &app.config); err != nil {
			log.Printf("配置文件解析失败: %v", err)
			backupCorruptFile(filepath.Join(dataDir, "config.json"))
		} else {
			app.fixConfig()
			// 快照对齐磁盘内容：配置未变时后续 saveConfig 全部跳过（fixConfig 有修正时下次写盘顺带归一化）
			app.configSaved = append(app.configSaved[:0], data...)
			return
		}
	}
	app.config = defaultConfig()
	app.fixConfig()
	app.saveConfig()
}

// fixConfig 修正非法配置值并同步速率限制到原子变量
func (app *App) fixConfig() {
	if app.config.SpeedLimitMbps <= 0 { app.config.SpeedLimitMbps = 5 }
	if app.config.MinSpeedMbps < 0 { app.config.MinSpeedMbps = 0 }
	if app.config.MinSpeedMbps > app.config.SpeedLimitMbps { app.config.MinSpeedMbps = app.config.SpeedLimitMbps }
	if app.config.SlowSwitchThreshold < 10 { app.config.SlowSwitchThreshold = 60 }
	if app.config.SlowSwitchThreshold > 90 { app.config.SlowSwitchThreshold = 90 }
	if app.config.SlowSwitchMaxAttempts <= 0 { app.config.SlowSwitchMaxAttempts = 3 }
	if app.config.DailyQuotaMinGB <= 0 { app.config.DailyQuotaMinGB = 150 }
	if app.config.DailyQuotaMaxGB <= 0 { app.config.DailyQuotaMaxGB = 200 }
	if app.config.DailyQuotaMaxGB < app.config.DailyQuotaMinGB { app.config.DailyQuotaMaxGB = app.config.DailyQuotaMinGB }
	// sleep 区间允许 0（连续下载），仅修正负值；validateConfig 已保证 min<=max
	if app.config.SleepMinMinutes < 0 { app.config.SleepMinMinutes = 10 }
	if app.config.SleepMaxMinutes < 0 { app.config.SleepMaxMinutes = 20 }
	if app.config.SleepMaxMinutes < app.config.SleepMinMinutes { app.config.SleepMaxMinutes = app.config.SleepMinMinutes }
	// 时间字段兜底：被污染/手改的 config.json 可能带空串或非法时间，
	// 修复到合法值保证 GET /api/config 返回的配置能通过 POST 自身校验（回环自洽），
	// 否则前端整体回传配置（如添加地址）会被 400 拒绝
	if !validateTimeStr(app.config.ScheduleStart) { app.config.ScheduleStart = "00:00" }
	if !validateTimeStr(app.config.ScheduleEnd) { app.config.ScheduleEnd = "23:59" }
	if app.config.ScheduleStart == app.config.ScheduleEnd {
		app.config.ScheduleStart, app.config.ScheduleEnd = "00:00", "23:59"
	}
	for i := range app.config.URLs {
		if app.config.URLs[i].URL == "" { continue }
		s := app.config.URLs[i].Status
		if s != statusNormal && s != statusSlow && s != statusFailed && s != statusUnknown {
			app.config.URLs[i].Status = statusUnknown
		}
		if app.config.URLs[i].Attempts < 0 { app.config.URLs[i].Attempts = 0 }
	}
	app.currentSpeedLimit.Store(int64(app.config.SpeedLimitMbps))
}

// validateTimeStr 校验 HH:MM 格式时间字符串
func validateTimeStr(s string) bool {
	parts := strings.Split(s, ":")
	if len(parts) != 2 { return false }
	h, err := strconv.Atoi(parts[0])
	if err != nil || h < 0 || h > 23 { return false }
	m, err := strconv.Atoi(parts[1])
	if err != nil || m < 0 || m > 59 { return false }
	return true
}

// validateConfig 校验完整配置合法性
func validateConfig(cfg Config) error {
	if cfg.SpeedLimitMbps < 1 || cfg.SpeedLimitMbps > 1000 {
		return fmt.Errorf("速率限制须在 1~1000 Mbps 之间")
	}
	if cfg.MinSpeedMbps < 0 || cfg.MinSpeedMbps > cfg.SpeedLimitMbps {
		return fmt.Errorf("最低速率须在 0 至速率限制之间")
	}
	if cfg.SlowSwitchThreshold < 10 || cfg.SlowSwitchThreshold > 90 {
		return fmt.Errorf("慢速切换阈值须在 10%%~90%% 之间")
	}
	if cfg.SlowSwitchMaxAttempts < 1 || cfg.SlowSwitchMaxAttempts > 99 {
		return fmt.Errorf("慢速切换最大尝试次数须在 1~99 之间")
	}
	if cfg.DailyQuotaMinGB < 1 || cfg.DailyQuotaMinGB > 99999 {
		return fmt.Errorf("每日限额最小值须在 1~99999 GB 之间")
	}
	if cfg.DailyQuotaMaxGB < cfg.DailyQuotaMinGB || cfg.DailyQuotaMaxGB > 99999 {
		return fmt.Errorf("每日限额最大值须大于等于最小值且不超过 99999 GB")
	}
	if !validateTimeStr(cfg.ScheduleStart) {
		return fmt.Errorf("运行开始时间格式不正确，请使用 HH:MM 格式")
	}
	if !validateTimeStr(cfg.ScheduleEnd) {
		return fmt.Errorf("运行结束时间格式不正确，请使用 HH:MM 格式")
	}
	if parseTimeStr(cfg.ScheduleStart) == parseTimeStr(cfg.ScheduleEnd) {
		return fmt.Errorf("运行开始时间与结束时间不能相同")
	}
	if !cfg.SleepDisabled {
		if cfg.SleepMinMinutes < 0 || cfg.SleepMinMinutes > 1440 {
			return fmt.Errorf("休息间隔最小值须在 0~1440 分钟之间")
		}
		if cfg.SleepMaxMinutes < cfg.SleepMinMinutes || cfg.SleepMaxMinutes > 1440 {
			return fmt.Errorf("休息间隔最大值须大于等于最小值且不超过 1440 分钟")
		}
	}
	return nil
}

// writeFileAtomic 先写同目录临时文件再替换，避免断电/磁盘满导致目标文件截断损坏
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil { return err }
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil { tmp.Close(); os.Remove(name); return err }
	if err := tmp.Close(); err != nil { os.Remove(name); return err }
	if err := os.Chmod(name, perm); err != nil { os.Remove(name); return err }
	if err := os.Rename(name, path); err != nil { os.Remove(name); return err }
	return nil
}

// saveConfig 持久化配置到 config.json；序列化结果与上次落盘一致时直接跳过，
// 消除下载热循环中"状态未变也重写"的无效写盘（issue #13 主因之一）
func (app *App) saveConfig() {
	data, err := json.MarshalIndent(app.config, "", "  ")
	if err != nil { log.Printf("配置序列化失败: %v", err); return }
	if bytes.Equal(data, app.configSaved) { return }
	if err := writeFileAtomic(filepath.Join(dataDir, "config.json"), data, 0600); err != nil {
		log.Printf("配置文件写入失败: %v", err); return
	}
	app.configSaved = append(app.configSaved[:0], data...)
}

// --- 持久化：流量统计 ---

// loadStats 从 stats.json 加载流量统计，文件损坏时备份后重置
func (app *App) loadStats() {
	data, err := os.ReadFile(filepath.Join(dataDir, "stats.json"))
	if err == nil {
		if err := json.Unmarshal(data, &app.stats); err != nil {
			log.Printf("统计数据解析失败: %v", err)
			backupCorruptFile(filepath.Join(dataDir, "stats.json"))
		} else {
			if app.stats.Daily == nil { app.stats.Daily = make(map[string]uint64) }
			app.statsSaved = append(app.statsSaved[:0], data...) // 快照对齐磁盘内容
			return
		}
	}
	app.stats = Stats{Daily: make(map[string]uint64), TodayDate: time.Now().Format("2006-01-02")}
}

// saveStats 持久化流量统计到 stats.json；内容与上次落盘一致时直接跳过
func (app *App) saveStats() {
	data, err := json.MarshalIndent(app.stats, "", "  ")
	if err != nil { log.Printf("统计序列化失败: %v", err); return }
	if bytes.Equal(data, app.statsSaved) { return }
	if err := writeFileAtomic(filepath.Join(dataDir, "stats.json"), data, 0600); err != nil {
		log.Printf("统计文件写入失败: %v", err); return
	}
	app.statsSaved = append(app.statsSaved[:0], data...)
}

// --- 持久化：按天日志（JSONL 追加写） ---

const (
	logCap         = 1000        // 内存中保留的日志条数上限
	progressWindow = time.Minute // 下载进度日志聚合窗口
)

// logFilePath 返回指定日期的日志文件路径（JSONL 追加格式）
func logFilePath(date string) string {
	return filepath.Join(logsDir, "log-"+date+".jsonl")
}

// legacyLogFilePath 旧版整文件 JSON 格式的日志文件路径（仅兼容读取）
func legacyLogFilePath(date string) string {
	return filepath.Join(logsDir, "log-"+date+".json")
}

// logDateOf 从日志文件名提取日期，兼容新版 .jsonl 与旧版 .json
func logDateOf(name string) (string, bool) {
	for _, suffix := range []string{".jsonl", ".json"} {
		if strings.HasPrefix(name, "log-") && strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(strings.TrimPrefix(name, "log-"), suffix), true
		}
	}
	return "", false
}

// loadLogsFromFile 从指定日期的日志文件加载条目：优先 JSONL 追加格式（坏行仅跳过该行），
// 兼容旧版整文件 JSON；返回最近 logCap 条。
func loadLogsFromFile(date string) []LogEntry {
	if data, err := os.ReadFile(logFilePath(date)); err == nil {
		var entries []LogEntry
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			var e LogEntry
			if json.Unmarshal(line, &e) == nil && e.Time != "" {
				entries = append(entries, e)
			}
		}
		if len(entries) > logCap { return entries[len(entries)-logCap:] }
		return entries
	}
	data, err := os.ReadFile(legacyLogFilePath(date))
	if err != nil { return nil }
	var result struct{ Entries []LogEntry `json:"entries"` }
	if err := json.Unmarshal(data, &result); err != nil {
		log.Printf("日志文件 %s 解析失败: %v", date, err)
		return nil
	}
	if len(result.Entries) > logCap { return result.Entries[len(result.Entries)-logCap:] }
	return result.Entries
}

// addLog 追加日志条目到内存并直写当日 JSONL 文件（经 bufio 缓冲，由 autoSaver
// 定期刷盘，崩溃最多丢缓冲内几条）。超出上限时淘汰最早的记录；
// 事件日志会先冲掉聚合中的下载进度，保持时序。
func (app *App) addLog(msg string) {
	if app.progress.count > 0 { app.flushProgress() }
	e := LogEntry{Time: time.Now().Format("15:04:05"), Msg: msg}
	app.todayLogs = append(app.todayLogs, e)
	if len(app.todayLogs) > logCap {
		app.todayLogs = app.todayLogs[len(app.todayLogs)-logCap:]
	}
	if app.logEnc == nil { app.openLogFile() }
	if app.logEnc != nil {
		if err := app.logEnc.Encode(e); err != nil {
			// 写入失败（如磁盘满，bufio 错误为粘性）：丢弃句柄，下次 addLog 重开重试，
			// 否则当天文件日志会静默失效；失败条目仅保留在内存
			app.logFileErr("日志写入失败", err)
			app.dropLogFile()
		}
	}
}

// openLogFile 惰性打开当日日志文件（追加模式）；打开失败仅保留内存日志
func (app *App) openLogFile() {
	f, err := os.OpenFile(logFilePath(app.todayLogsDate), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		app.logFileErr("日志文件打开失败", err)
		return
	}
	app.logFile = f
	app.logBuf = bufio.NewWriter(f)
	app.logEnc = json.NewEncoder(app.logBuf)
}

// logFileErr 日志文件错误限频记录（每分钟至多一条），避免磁盘故障时随 addLog 高频刷屏
func (app *App) logFileErr(prefix string, err error) {
	if time.Since(app.lastLogFileErr) > time.Minute {
		app.lastLogFileErr = time.Now()
		log.Printf("%s: %v", prefix, err)
	}
}

// flushLogs 把缓冲中的日志条目刷入文件；失败则丢弃句柄，下次 addLog 重开重试
func (app *App) flushLogs() {
	if app.logBuf == nil { return }
	if err := app.logBuf.Flush(); err != nil {
		app.logFileErr("日志刷盘失败", err)
		app.dropLogFile()
	}
}

// dropLogFile 丢弃当前日志文件句柄（写入失败时使用），下次 addLog 重新打开
func (app *App) dropLogFile() {
	if app.logFile != nil { app.logFile.Close() }
	app.logFile, app.logBuf, app.logEnc = nil, nil, nil
}

// closeLogFile 冲缓冲并关闭当前日志文件（日期切换/退出时调用，下次 addLog 重新打开）
func (app *App) closeLogFile() {
	if app.logFile == nil { return }
	app.flushLogs()
	app.dropLogFile()
}

// migrateLegacyTodayLog 把旧版整文件格式的当日日志一次性迁移为 JSONL 后删除旧文件。
// 历史日期的旧文件保留只读，由 loadLogsFromFile 兼容读取、cleanOldLogs 统一清理。
func (app *App) migrateLegacyTodayLog() {
	data, err := os.ReadFile(legacyLogFilePath(app.todayLogsDate))
	if err != nil { return }
	var result struct{ Entries []LogEntry `json:"entries"` }
	if json.Unmarshal(data, &result) != nil || len(result.Entries) == 0 { return }
	if cur, err := os.ReadFile(logFilePath(app.todayLogsDate)); err == nil && len(cur) > 0 {
		return // 新格式已有内容，避免重复导入
	}
	app.openLogFile()
	if app.logEnc == nil { return }
	ok := true
	for _, e := range result.Entries {
		if app.logEnc.Encode(e) != nil { ok = false; break }
	}
	app.closeLogFile()
	if ok {
		os.Remove(legacyLogFilePath(app.todayLogsDate))
	} else {
		// 迁移不完整：丢弃半成品，保留旧文件下次启动重试
		os.Remove(logFilePath(app.todayLogsDate))
		log.Printf("日志迁移失败，已保留旧格式文件")
	}
}

// logDownloadStart 记录下载开始：同源连续轮次不重复记录（进度由 addProgress 聚合）
func (app *App) logDownloadStart(u string) {
	if app.progress.url == u && app.progress.count > 0 { return }
	app.flushProgress()
	app.progress.url = u
	app.addLog("开始下载: " + u)
}

// addProgress 聚合同源连续完成的下载，窗口期满输出一条合并日志，
// 避免高频小文件场景每秒产生"开始下载/下载完成"刷屏
func (app *App) addProgress(u string, n uint64) {
	if app.progress.url != u {
		app.flushProgress()
		app.progress.url = u
	}
	app.progress.count++
	app.progress.bytes += n
	if time.Since(app.progress.lastFlush) >= progressWindow { app.flushProgress() }
}

// flushProgress 立即输出当前聚合窗口的下载完成情况
func (app *App) flushProgress() {
	p := &app.progress
	p.lastFlush = time.Now()
	if p.count == 0 { return }
	count, total := p.count, p.bytes
	p.count, p.bytes = 0, 0
	if count == 1 {
		app.addLog(fmt.Sprintf("下载完成: %s", formatBytes(total)))
	} else {
		app.addLog(fmt.Sprintf("下载完成: %s × %d 次", formatBytes(total), count))
	}
}

// getLogDates 获取所有可用日志日期，按降序排列
func (app *App) getLogDates() []string {
	dateSet := make(map[string]bool)
	dateSet[app.todayLogsDate] = true
	files, err := os.ReadDir(logsDir)
	if err == nil {
		for _, f := range files {
			if date, ok := logDateOf(f.Name()); ok { dateSet[date] = true }
		}
	}
	dates := make([]string, 0, len(dateSet))
	for d := range dateSet { dates = append(dates, d) }
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	return dates
}

// cleanOldLogs 清理超过 7 天的历史日志文件
func (app *App) cleanOldLogs() {
	cutoff := time.Now().AddDate(0, 0, -7).Format("2006-01-02")
	files, err := os.ReadDir(logsDir)
	if err == nil {
		for _, f := range files {
			if date, ok := logDateOf(f.Name()); ok && date < cutoff {
				os.Remove(filepath.Join(logsDir, f.Name()))
				app.addLog("已清理过期日志: " + date)
			}
		}
	}
}

// --- 随机额度 ---

// rollTodayQuota 在 [min, max] 范围内随机生成今日流量限额
func (app *App) rollTodayQuota() {
	min := app.config.DailyQuotaMinGB
	max := app.config.DailyQuotaMaxGB
	if max <= min { app.stats.TodayQuotaGB = min } else {
		app.stats.TodayQuotaGB = rand.Intn(max-min+1) + min
	}
	app.addLog(fmt.Sprintf("今日流量限额已生成: %d GB", app.stats.TodayQuotaGB))
}

// --- 日期与调度 ---

// checkDateChange 日期变更时重置计数器、归档昨日数据、清理过期日志和统计
func (app *App) checkDateChange() {
	today := time.Now().Format("2006-01-02")
	if app.stats.TodayDate == today { return }
	app.closeLogFile() // 昨日条目已逐条追加，冲缓冲关闭，下次 addLog 打开新日期文件
	if app.stats.TodayDate != "" && app.stats.TodayBytes > 0 {
		app.stats.Daily[app.stats.TodayDate] = app.stats.TodayBytes
	}
	app.stats.TodayBytes = 0
	app.stats.TodayDate = today
	app.todayLogs = []LogEntry{}
	app.todayLogsDate = today
	app.addLog("日期更新，流量计数器已重置")
	app.rollTodayQuota()
	app.cleanOldLogs()
	thisYear := time.Now().Format("2006")
	for k := range app.stats.Daily {
		if !strings.HasPrefix(k, thisYear) { delete(app.stats.Daily, k) }
	}
	// 日期变更：全量重置所有源的慢切换计数器与连续僵死计数
	for i := range app.config.URLs {
		app.config.URLs[i].Attempts = 0
	}
	app.zeroStallCounts = nil
	app.saveConfig()
}

// parseTimeStr 将 HH:MM 解析为自午夜起的分钟数
func parseTimeStr(s string) int {
	parts := strings.Split(s, ":")
	if len(parts) != 2 { return 0 }
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	return h*60 + m
}

// isInSchedule 判断当前时间是否在配置的运行时段内，支持跨午夜
func (app *App) isInSchedule() bool {
	nowMin := time.Now().Hour()*60 + time.Now().Minute()
	start := parseTimeStr(app.config.ScheduleStart)
	end := parseTimeStr(app.config.ScheduleEnd)
	if start <= end { return nowMin >= start && nowMin <= end }
	return nowMin >= start || nowMin <= end
}

// isQuotaReached 判断今日流量是否已达限额
func (app *App) isQuotaReached() bool {
	if app.stats.TodayQuotaGB <= 0 { return false }
	return app.stats.TodayBytes >= uint64(app.stats.TodayQuotaGB)*1_000_000_000
}

// sleepWithCheck 可中断的休眠，每秒检测 isRunning 状态
func (app *App) sleepWithCheck(seconds int) {
	for i := 0; i < seconds; i++ {
		if !app.isRunning.Load() { return }
		time.Sleep(time.Second)
	}
}

// --- 下载引擎 ---

// userAgents 轮换使用的 User-Agent 列表
var userAgents = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:123.0) Gecko/20100101 Firefox/123.0",
	"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/122.0.0.0 Safari/537.36",
}

// compatTLSConfig 返回兼容旧版 TLS 1.2 RSA-GCM 套件的 TLS 配置：
// 在 Go 默认安全套件基础上加入静态 RSA AES-GCM（如广东电信测速节点 gz.10000gd.tech:12348）。
// 注：crypto/tls 会忽略 CipherSuites 切片顺序并自行排序，且 TLS 1.3 套件不受此字段影响；
// 始终保持证书校验开启。
func compatTLSConfig() *tls.Config {
	defaults := tls.CipherSuites()
	suites := make([]uint16, 0, len(defaults)+2)
	for _, s := range defaults {
		suites = append(suites, s.ID)
	}
	suites = append(suites,
		tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
	)
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		CipherSuites: suites,
	}
}

// downloadTransport 全局复用：http.Transport 持有的空闲连接随其自身生命周期管理，
// 每次下载新建 Transport 会导致连接与 readLoop/writeLoop goroutine 累积泄漏
// （修复前实测：高频小文件场景 100 秒内泄漏 239 对 goroutine，内存涨至 173 MB）。
// 刻意不开启 ForceAttemptHTTP2，保持与历史版本一致的 HTTP/1.1：单流串行限速下载
// 用不到多路复用，还可避免 HTTP/2 默认 4 MiB 单流用户态缓冲与帧开销。
var downloadTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSClientConfig:       compatTLSConfig(),
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
	IdleConnTimeout:       90 * time.Second,
	MaxIdleConns:          8,
	MaxIdleConnsPerHost:   2,
}

// downloadClient 下载专用客户端，不设整体 Timeout（原因见 doDownload）
var downloadClient = &http.Client{Transport: downloadTransport}

// downloadBuf 下载读缓冲：doDownload 仅由 downloadWorker 串行调用，复用避免每次 256KB 分配
var downloadBuf = make([]byte, 256*1024)

// stallTimeout 返回生效的读空闲超时时长
func (app *App) stallTimeout() time.Duration {
	if app.readStallTimeout > 0 { return app.readStallTimeout }
	return defaultReadStallTimeout
}

// cancelDownloadLocked 立即中断正在进行的下载请求（调用方须持有 app.mu）
func (app *App) cancelDownloadLocked(cause error) {
	if app.downloadCancel != nil {
		app.downloadCancel(cause)
	}
}

// parseRetryAfter 解析 HTTP Retry-After 响应头（支持秒数与 HTTP-Date），
// 缺失或非法时回退默认值，结果钳制在 [minRetryAfter, maxRetryAfter]。
func parseRetryAfter(header string) time.Duration {
	s := strings.TrimSpace(header)
	if s == "" { return defaultRetryAfter }
	var d time.Duration
	if sec, err := strconv.Atoi(s); err == nil {
		d = time.Duration(sec) * time.Second
	} else if t, err := http.ParseTime(s); err == nil {
		d = time.Until(t)
	} else {
		return defaultRetryAfter
	}
	if d < minRetryAfter { return minRetryAfter }
	if d > maxRetryAfter { return maxRetryAfter }
	return d
}

// isURLCooling 判断指定 URL 是否处于 429 冷却期内（调用方须持有 app.mu）
func (app *App) isURLCooling(rawURL string, now time.Time) bool {
	if app.urlCooldown == nil { return false }
	until, ok := app.urlCooldown[rawURL]
	if !ok { return false }
	if !now.Before(until) {
		delete(app.urlCooldown, rawURL)
		return false
	}
	return true
}

// nextCooldownWait 当所有非 failed 源均处于 429 冷却期时，返回距最早解封的等待时长；
// 若无冷却中的可用源则返回 0（调用方须持有 app.mu）。
func (app *App) nextCooldownWait() time.Duration {
	now := time.Now()
	var minWait time.Duration
	for i := range app.config.URLs {
		u := &app.config.URLs[i]
		if u.URL == "" || u.Status == statusFailed { continue }
		until, ok := app.urlCooldown[u.URL]
		if !ok || !now.Before(until) { continue }
		w := until.Sub(now)
		if minWait == 0 || w < minWait { minWait = w }
	}
	return minWait
}

// pickNextURL 选源（自动跳过 429 冷却期内的源）。
// triggeredBySlow=true 表示慢切换触发（候选={normal,unknown}，无候选返回 nil）；
// false 表示 EOF 后新轮次（优先 {normal,unknown}，无则用 slow 兑底，failed 不选）。
func (app *App) pickNextURL(triggeredBySlow bool) *URLEntry {
	now := time.Now()
	var normal, slow []int
	for i := range app.config.URLs {
		u := &app.config.URLs[i]
		if u.URL == "" || app.isURLCooling(u.URL, now) { continue }
		switch u.Status {
		case statusNormal, statusUnknown:
			normal = append(normal, i)
		case statusSlow:
			slow = append(slow, i)
		}
	}
	rand.Shuffle(len(normal), func(i, j int) { normal[i], normal[j] = normal[j], normal[i] })
	rand.Shuffle(len(slow), func(i, j int) { slow[i], slow[j] = slow[j], slow[i] })
	if len(normal) > 0 { return &app.config.URLs[normal[0]] }
	if triggeredBySlow { return nil } // 慢切换不兑底 slow
	if len(slow) > 0 { return &app.config.URLs[slow[0]] }
	return nil
}

// recordReadStallLocked 处理读空闲僵死后的状态流转（调用方须持有 app.mu）：
// 已传输数据后断流视为瞬态网络异常不标 failed；连续 maxZeroByteStalls 次 0 字节僵死才标 failed。
func (app *App) recordReadStallLocked(rawURL string, downloaded uint64, err error) {
	if downloaded > 0 {
		delete(app.zeroStallCounts, rawURL)
		app.addLog(fmt.Sprintf("连接僵死已断开，本轮跳过: %v (已传输 %s)", err, formatBytes(downloaded)))
		return
	}
	if app.zeroStallCounts == nil { app.zeroStallCounts = make(map[string]int) }
	app.zeroStallCounts[rawURL]++
	cnt := app.zeroStallCounts[rawURL]
	if cnt >= maxZeroByteStalls {
		app.addLog(fmt.Sprintf("连接连续 %d 次无数据僵死，标记源失败: %s", cnt, rawURL))
		if curEntry := app.findURLEntry(rawURL); curEntry != nil { curEntry.Status = statusFailed }
		delete(app.zeroStallCounts, rawURL)
		app.saveConfig()
	} else {
		app.addLog(fmt.Sprintf("连接僵死已断开，本轮跳过（连续无数据 %d/%d 次）: %s", cnt, maxZeroByteStalls, rawURL))
	}
}

// findURLEntry 返回指定 URL 的条目指针，找不到返回 nil
func (app *App) findURLEntry(rawURL string) *URLEntry {
	for i := range app.config.URLs {
		if app.config.URLs[i].URL == rawURL { return &app.config.URLs[i] }
	}
	return nil
}

// downloadWorker 主下载循环：检查调度/额度 → 选择地址 → 执行下载 → 休眠
func (app *App) downloadWorker() {
	for {
		if !app.isRunning.Load() { time.Sleep(time.Second); continue }

		app.mu.Lock()
		if !app.isInSchedule() {
			app.status = "out_of_schedule"; app.shouldStop.Store(true)
			app.currentURL = ""
			app.mu.Unlock(); app.sleepWithCheck(30); continue
		}
		if app.isQuotaReached() {
			app.status = "quota_reached"; app.shouldStop.Store(true)
			app.currentURL = ""
			app.mu.Unlock(); app.sleepWithCheck(60); continue
		}
		if len(app.config.URLs) == 0 {
			app.addLog("没有配置下载地址，服务已停止")
			app.isRunning.Store(false); app.status = "stopped"; app.shouldStop.Store(true)
			app.stats.Enabled = false; app.saveStats()
			app.mu.Unlock(); continue
		}
		// EOF 后新轮次选源：优先 {normal,unknown}，无则用 slow 兑底，failed 与冷却中不选
		entry := app.pickNextURL(false)
		if entry == nil {
			if wait := app.nextCooldownWait(); wait > 0 {
				waitSec := int(wait.Seconds()) + 1
				app.status = "sleeping"
				app.currentURL = ""
				app.addLog(fmt.Sprintf("所有可用源均处于限流冷却中，等待 %s 后继续", formatDurationBrief(wait)))
				app.mu.Unlock()
				app.sleepWithCheck(waitSec)
				continue
			}
			app.addLog("没有可用下载地址，服务已停止")
			app.isRunning.Store(false); app.status = "stopped"; app.shouldStop.Store(true)
			app.stats.Enabled = false; app.saveStats()
			app.mu.Unlock(); continue
		}
		sleepMin := app.config.SleepMinMinutes; sleepMax := app.config.SleepMaxMinutes
		sleepDisabled := app.config.SleepDisabled
		urlCount := len(app.config.URLs)
		app.mu.Unlock()

		// 单源时重试一次，多源不重试（由选源轮换覆盖）
		maxTries := 1
		if urlCount == 1 { maxTries = 2 }

		var succeeded, slowSwitched, stopped, skipSleep bool
		for try := 0; try < maxTries; try++ {
			if !app.isRunning.Load() { break }
			u := entry.URL
			allowed, transient := isAllowedURL(u)
			if !allowed {
				app.mu.Lock()
				if transient {
					// DNS 瞬时失败：只跳过本轮，不持久化 failed，避免网络抖动误杀源；
					// 限频记录，防止休息被禁用的配置下刷屏
					if time.Since(app.lastDNSSkipLog) > time.Minute {
						app.lastDNSSkipLog = time.Now()
						app.addLog("暂时无法解析域名，本轮跳过: " + u)
					}
				} else {
					app.addLog("URL 不安全，已跳过: " + u)
					if e := app.findURLEntry(u); e != nil { e.Status = statusFailed }
					app.saveConfig()
				}
				app.mu.Unlock()
				break
			}

			// 进入下载：重置会话级状态（锁内复检 isRunning，防止 DNS 耗时期间已停服却覆盖状态）
			app.mu.Lock()
			if !app.isRunning.Load() {
				app.mu.Unlock()
				stopped = true
				break
			}
			app.currentURL = u
			app.currentURLStart = time.Now()
			app.shouldSwitch.Store(false)
			app.sessionSlowTriggered = false
			app.noCandidateNotified = false
			app.status = "running"; app.shouldStop.Store(false)
			app.logDownloadStart(u)
			app.mu.Unlock()

			downloaded, err := app.doDownload(u)

			app.mu.Lock()
			curEntry := app.findURLEntry(u)
			var rlErr *rateLimitError
			switch {
			case errors.Is(err, errUserStop):
				// 用户停止 / 调度外 / 达限额：不改源状态、不进入休眠，立即返回外层重检状态
				if downloaded > 0 {
					app.addProgress(u, downloaded)
					app.flushProgress()
				}
				app.currentURL = ""
				app.mu.Unlock()
				stopped = true
			case errors.Is(err, errSlowSwitch):
				// 状态与 attempts 已由判定器更新，此处仅记录日志
				app.addLog(fmt.Sprintf("低速切换，已传输 %s", formatBytes(downloaded)))
				app.mu.Unlock()
				// 慢切换后立即尝试选下一个源（候选={normal,unknown}）
				app.mu.Lock()
				next := app.pickNextURL(true)
				app.mu.Unlock()
				if next != nil {
					entry = next
					slowSwitched = true
					continue // 慢切换不睡觉，直接试下一个源
				}
				// 无候选：不切，当前源慢跑，退出 for-try
				app.mu.Lock()
				app.addLog("无可用候选源，当前源继续慢跑")
				app.mu.Unlock()
			case errors.Is(err, errReadStall):
				app.recordReadStallLocked(u, downloaded, err)
				app.currentURL = ""
				app.mu.Unlock()
				skipSleep = true
				app.sleepWithCheck(5) // 短暂退避后重连/换源，避免长睡错过重拨恢复
			case errors.As(err, &rlErr):
				// HTTP 429 限流：记入内存冷却期，不标 failed，立刻切往其他健康源
				if app.urlCooldown == nil { app.urlCooldown = make(map[string]time.Time) }
				app.urlCooldown[u] = time.Now().Add(rlErr.retryAfter)
				app.addLog(fmt.Sprintf("触发限流 (HTTP 429)，冷却 %s 后重试: %s", formatDurationBrief(rlErr.retryAfter), u))
				app.currentURL = ""
				app.mu.Unlock()
				skipSleep = true
			case err != nil:
				app.addLog(fmt.Sprintf("下载异常: %v (已传输 %s)", err, formatBytes(downloaded)))
				if curEntry != nil { curEntry.Status = statusFailed }
				app.saveConfig()
				app.mu.Unlock()
			default: // EOF 成功
				delete(app.zeroStallCounts, u)
				if app.sessionSlowTriggered {
					// 本次下载期间触发过慢判定且未达标，保持原状态
					app.addLog(fmt.Sprintf("下载完成但低速未恢复: %s", formatBytes(downloaded)))
				} else {
					app.addProgress(u, downloaded) // 聚合输出，避免高频小文件刷屏
					if curEntry != nil { curEntry.Status = statusNormal; curEntry.Attempts = 0 }
					app.saveConfig()
				}
				app.mu.Unlock()
				succeeded = true
			}
			if stopped || succeeded || skipSleep || errors.Is(err, errSlowSwitch) { break }
			// 非慢切换的失败：单源重试场景下再试一次
			if try+1 < maxTries && app.isRunning.Load() {
				app.mu.Lock(); app.addLog("下载失败，重试该地址"); app.mu.Unlock()
			}
		}

		if !app.isRunning.Load() || stopped || slowSwitched || skipSleep { continue }

		// 休息逻辑（sleepSec==0 时不记日志，防止连续下载配置下刷屏）
		if !succeeded && !sleepDisabled {
			if sleepMax < sleepMin { sleepMax = sleepMin }
			sleepMinSec := sleepMin * 60; sleepMaxSec := sleepMax * 60
			sleepSec := sleepMinSec
			if sleepMaxSec > sleepMinSec { sleepSec = rand.Intn(sleepMaxSec-sleepMinSec) + sleepMinSec }
			app.mu.Lock(); app.status = "sleeping"
			if sleepSec > 0 { app.addLog(fmt.Sprintf("所有地址均失败，休息 %d 分 %d 秒", sleepSec/60, sleepSec%60)) }
			app.mu.Unlock()
			app.sleepWithCheck(sleepSec)
		} else if succeeded && !sleepDisabled {
			if sleepMax < sleepMin { sleepMax = sleepMin }
			sleepMinSec := sleepMin * 60; sleepMaxSec := sleepMax * 60
			sleepSec := sleepMinSec
			if sleepMaxSec > sleepMinSec { sleepSec = rand.Intn(sleepMaxSec-sleepMinSec) + sleepMinSec }
			app.mu.Lock(); app.status = "sleeping"
			if sleepSec > 0 { app.addLog(fmt.Sprintf("休息 %d 分 %d 秒", sleepSec/60, sleepSec%60)) }
			app.mu.Unlock()
			app.sleepWithCheck(sleepSec)
		}
	}
}

// classifyCancel 将 context.Cause 归类为语义化的下载中断错误
func classifyCancel(cause error, stallTimeout time.Duration) error {
	switch {
	case errors.Is(cause, errUserStop):
		return errUserStop
	case errors.Is(cause, errSlowSwitch):
		return errSlowSwitch
	case errors.Is(cause, errReadStall):
		return fmt.Errorf("%w（%s 无数据）", errReadStall, formatDurationBrief(stallTimeout))
	default:
		return cause
	}
}

// sleepContext 可被 ctx 立即中断的休眠，睡满返回 true，被取消返回 false
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 { return true }
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// newUUIDv4 生成随机 RFC 4122 v4 UUID（crypto/rand 失败时回退 math/rand）
func newUUIDv4() string {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		for i := range b { b[i] = byte(rand.Intn(256)) }
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:])
}

// newRandHex 生成 16 位随机小写十六进制字符串
func newRandHex() string {
	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		for i := range b { b[i] = byte(rand.Intn(256)) }
	}
	var dst [16]byte
	hex.Encode(dst[:], b[:])
	return string(dst[:])
}

// expandURLPlaceholders 展开路径/查询串中的动态占位符
func expandURLPlaceholders(s string) string {
	if !strings.ContainsRune(s, '{') { return s }
	if strings.Contains(s, "{timestamp}") {
		s = strings.ReplaceAll(s, "{timestamp}", strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	if strings.Contains(s, "{uuid}") {
		s = strings.ReplaceAll(s, "{uuid}", newUUIDv4())
	}
	if strings.Contains(s, "{rand}") {
		s = strings.ReplaceAll(s, "{rand}", newRandHex())
	}
	return s
}

// resolveURL 在发起请求前展开 URL 中的动态占位符（仅作用于 path/query，
// 保持 scheme/host 不变，避免占位符绕过 SSRF 校验）。无占位符或解析失败时原样返回。
func resolveURL(rawURL string) string {
	if !strings.ContainsRune(rawURL, '{') { return rawURL }
	u, err := url.Parse(rawURL)
	if err != nil { return rawURL }
	if u.RawPath != "" {
		// 只展开 RawPath 一次再反解回 Path，避免两边随机值不同导致 EscapedPath 丢弃 RawPath
		if expanded := expandURLPlaceholders(u.RawPath); expanded != u.RawPath {
			u.RawPath = expanded
			if p, err := url.PathUnescape(expanded); err == nil {
				u.Path = p
			}
		}
	} else {
		u.Path = expandURLPlaceholders(u.Path)
	}
	u.RawQuery = expandURLPlaceholders(u.RawQuery)
	return u.String()
}

// doDownload 执行单次 HTTP 下载，按速率限制节流并累计流量。
// 通过带 cause 的 context 统一响应用户停止/调度限额、慢速切源与读空闲超时，
// 避免黑洞 TCP 连接永久阻塞在 resp.Body.Read。
func (app *App) doDownload(rawURL string) (uint64, error) {
	// 不设 Client.Timeout：它覆盖含读 body 的端到端总时长，大文件 × 低限速（如 3GB @ 2Mbps）
	// 会被整体误杀并把源标 failed。改由 Transport 阶段超时 + 读空闲看门狗 + 外部 cancel 协同控制。
	// 复用包级 downloadClient / downloadBuf，避免连接与缓冲随每次下载泄漏/重建。
	ctx, cancel := context.WithCancelCause(context.Background())

	// 锁内复检停止/切换标志并注册 cancel，与 handleToggle/speedTracker/slowSwitchJudge 无竞态窗口
	app.mu.Lock()
	if app.shouldStop.Load() || !app.isRunning.Load() {
		app.mu.Unlock()
		cancel(nil)
		return 0, errUserStop
	}
	if app.shouldSwitch.Load() {
		app.mu.Unlock()
		cancel(nil)
		return 0, errSlowSwitch
	}
	app.downloadCancel = cancel
	stallTimeout := app.stallTimeout()
	app.mu.Unlock()

	// defer LIFO：先执行后注册的 resp.Body.Close()（保证正常 EOF 连接复用），最后注销并 cancel
	defer func() {
		app.mu.Lock()
		app.downloadCancel = nil
		app.mu.Unlock()
		cancel(nil)
	}()

	req, err := http.NewRequestWithContext(ctx, "GET", resolveURL(rawURL), nil)
	if err != nil { return 0, err }
	req.Header.Set("User-Agent", userAgents[rand.Intn(len(userAgents))])
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := downloadClient.Do(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return 0, classifyCancel(cause, stallTimeout)
		}
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return 0, &rateLimitError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// 读空闲看门狗：仅在等待 Read 返回期间计时，收到数据即停表（限速休眠不计入超时）；
	// 初始给长时长后立即 Stop，由循环按 stallTimeout 重置，消除极短超时下初始化竞态。
	stallTimer := time.AfterFunc(time.Hour, func() {
		cancel(errReadStall)
	})
	stallTimer.Stop()
	defer stallTimer.Stop()

	buf := downloadBuf
	var total uint64; var chunkBytes int64; chunkStart := time.Now()
	limitMbps := app.currentSpeedLimit.Load()
	if limitMbps <= 0 { limitMbps = 1 }
	bytesPerSec := limitMbps * 1_000_000 / 8
	chunkTarget := bytesPerSec / 4
	if chunkTarget < 64*1024 { chunkTarget = 64 * 1024 }

	armed := false
	for {
		if cause := context.Cause(ctx); cause != nil {
			stallTimer.Stop()
			return total, classifyCancel(cause, stallTimeout)
		}
		if !armed {
			stallTimer.Reset(stallTimeout)
			armed = true
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			stallTimer.Stop()
			armed = false
			total += uint64(n); chunkBytes += int64(n)
			app.bytesAccumulator.Add(uint64(n)); app.bytesThisSecond.Add(uint64(n))
			if chunkBytes >= chunkTarget {
				elapsed := time.Since(chunkStart)
				expected := time.Duration(float64(chunkBytes) / float64(bytesPerSec) * float64(time.Second))
				if expected > elapsed {
					if !sleepContext(ctx, expected-elapsed) {
						return total, classifyCancel(context.Cause(ctx), stallTimeout)
					}
				}
				// 在当前块节流完成后再读取最新限速，避免动态骤降限速时单次 sleep 过长
				limitMbps = app.currentSpeedLimit.Load()
				if limitMbps <= 0 { limitMbps = 1 }
				bytesPerSec = limitMbps * 1_000_000 / 8
				chunkTarget = bytesPerSec / 4
				if chunkTarget < 64*1024 { chunkTarget = 64 * 1024 }
				chunkBytes = 0; chunkStart = time.Now()
			}
		}
		if readErr != nil {
			stallTimer.Stop()
			if readErr == io.EOF { return total, nil }
			if cause := context.Cause(ctx); cause != nil {
				return total, classifyCancel(cause, stallTimeout)
			}
			return total, readErr
		}
	}
}

// --- 后台协程 ---

// speedTracker 每秒更新速率、累计流量、检查调度/额度状态
func (app *App) speedTracker() {
	for range time.NewTicker(time.Second).C {
		delta := app.bytesAccumulator.Swap(0)
		speedBytes := app.bytesThisSecond.Swap(0)
		app.mu.Lock()
		if delta > 0 { app.stats.TodayBytes += delta }
		app.checkDateChange()
		mbps := float64(speedBytes) * 8 / 1e6
		if !app.isRunning.Load() || app.status != "running" {
			// 非下载态（休眠/停止/调度外/限额外）记 -1 哨兵：慢判定跳过，
			// 避免空闲秒被误计为低速导致误切换
			mbps = -1
		}
		app.speedMbps = mbps
		if app.speedMbps < 0 { app.speedMbps = 0 } // 实时速率对前端展示为 0
		app.speedHistory = append(app.speedHistory, mbps)
		if len(app.speedHistory) > 60 { app.speedHistory = app.speedHistory[len(app.speedHistory)-60:] }
		if app.isRunning.Load() {
			if !app.isInSchedule() {
				app.shouldStop.Store(true); app.status = "out_of_schedule"
				app.cancelDownloadLocked(errUserStop)
			} else if app.isQuotaReached() {
				app.shouldStop.Store(true); app.status = "quota_reached"
				app.cancelDownloadLocked(errUserStop)
			} else {
				app.shouldStop.Store(false)
			}
		}
		app.mu.Unlock()
	}
}

// autoSaver 每 60 秒定时持久化统计并刷日志缓冲（saveStats 对无变化内容自动跳过）
func (app *App) autoSaver() {
	for range time.NewTicker(60 * time.Second).C {
		app.mu.Lock()
		app.saveStats()
		app.flushLogs()
		app.mu.Unlock()
	}
}

// lowSpeedRatio 统计有效采样中低于 minSpeed 的秒数占比（-1 为空闲哨兵，跳过），
// 返回百分整数；无有效采样返回 0（不触发切换）。
func lowSpeedRatio(hist []float64, minSpeed int) int {
	var low, valid int
	for _, v := range hist {
		if v < 0 { continue }
		valid++
		if v < float64(minSpeed) { low++ }
	}
	if valid == 0 { return 0 }
	return low * 100 / valid
}

// slowSwitchJudge 每 5 秒检测当前下载源是否持续低速，必要时触发切换。
// 判定逻辑：speedHistory 最近 60 个采样中，低于 MinSpeedMbps 的秒数占比超阈值 → 慢。
// 每个源开始下载后延迟 60s 才参与判定（兼任预热，避免慢启动误判）。
func (app *App) slowSwitchJudge() {
	for range time.NewTicker(5 * time.Second).C {
		app.mu.Lock()
		// 关闭 / 空闲 / 正在切换 / 预热未过 → 跳过
		if app.config.MinSpeedMbps <= 0 || !app.isRunning.Load() || app.shouldSwitch.Load() || app.currentURL == "" || app.currentURLStart.IsZero() {
			app.mu.Unlock(); continue
		}
		if time.Since(app.currentURLStart) < 60*time.Second { app.mu.Unlock(); continue }
		cur := app.currentURL
		minSpeed := app.config.MinSpeedMbps
		threshold := app.config.SlowSwitchThreshold
		maxAttempts := app.config.SlowSwitchMaxAttempts
		hist := make([]float64, len(app.speedHistory))
		copy(hist, app.speedHistory)
		app.mu.Unlock()

		// 统计低速秒数占比（跳过空闲哨兵，见 lowSpeedRatio）
		ratio := lowSpeedRatio(hist, minSpeed)
		if ratio <= threshold { continue } // 不慢

		app.mu.Lock()
		// 重获锁后复检：避免下载已停止/已换源/正在切换时重复计数
		if !app.isRunning.Load() || app.currentURL != cur || app.shouldSwitch.Load() {
			app.mu.Unlock(); continue
		}
		// 标记本次下载期间触发过慢判定
		app.sessionSlowTriggered = true
		curEntry := app.findURLEntry(cur)
		if curEntry == nil { app.mu.Unlock(); continue }

		// 达最大尝试次数：静默不切（达 max 不重复打日志）
		if curEntry.Attempts >= maxAttempts { app.mu.Unlock(); continue }

		// 检查慢切换候选池（排除当前源与 429 冷却中源后的 {normal,unknown}）
		now := time.Now()
		hasCandidate := false
		for i := range app.config.URLs {
			u := &app.config.URLs[i]
			if u.URL == cur || app.isURLCooling(u.URL, now) { continue }
			if u.Status == statusNormal || u.Status == statusUnknown { hasCandidate = true; break }
		}

		if hasCandidate {
			curEntry.Status = statusSlow
			curEntry.Attempts++
			app.shouldSwitch.Store(true)
			app.cancelDownloadLocked(errSlowSwitch)
			app.addLog(fmt.Sprintf("%s 速率过低（低速占比 %d%%），切换下一个源（第 %d/%d 次）",
				cur, ratio, curEntry.Attempts, maxAttempts))
			app.saveConfig()
			app.mu.Unlock()
		} else {
			// 无候选：当前源标 slow（若还不是），不切，慢跑，日志去重
			if curEntry.Status != statusSlow { curEntry.Status = statusSlow }
			if !app.noCandidateNotified {
				app.noCandidateNotified = true
				app.addLog(fmt.Sprintf("%s 速率过低但无可用候选源，当前源继续慢跑（请检查链接质量或网络环境）", cur))
				app.saveConfig()
			}
			app.mu.Unlock()
		}
	}
}

// --- HTTP API ---

// isStalledLocked 判断是否处于“下载中但连续 stallUIThreshold 秒零速率”的停滞态（调用方须持有 app.mu）
func (app *App) isStalledLocked() bool {
	if !app.isRunning.Load() || app.status != "running" || app.currentURL == "" {
		return false
	}
	if len(app.speedHistory) < stallUIThreshold {
		return false
	}
	tail := app.speedHistory[len(app.speedHistory)-stallUIThreshold:]
	for _, v := range tail {
		if v != 0 { // >0 表示有流量，<0 为空闲哨兵（非连续下载态）
			return false
		}
	}
	return true
}

// handleStatus 返回运行状态、速率、历史流量等实时信息
func (app *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	app.mu.Lock(); defer app.mu.Unlock()
	var uptime int64
	if app.isRunning.Load() { uptime = int64(time.Since(app.startedAt).Seconds()) }
	hist := make([]float64, len(app.speedHistory))
	for i, v := range app.speedHistory {
		if v < 0 { v = 0 } // 空闲哨兵对前端图表按 0 展示
		hist[i] = v
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": app.status, "stalled": app.isStalledLocked(),
		"speed_mbps": app.speedMbps, "speed_history": hist,
		"today_bytes": app.stats.TodayBytes, "today_date": app.stats.TodayDate,
		"today_quota_gb": app.stats.TodayQuotaGB, "uptime_seconds": uptime,
	})
}

// handleToggle 切换服务启停状态
func (app *App) handleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" { http.Error(w, "", 405); return }
	app.mu.Lock(); defer app.mu.Unlock()
	nowRunning := !app.isRunning.Load(); app.isRunning.Store(nowRunning)
	if nowRunning {
		app.status = "running"; app.shouldStop.Store(false); app.startedAt = time.Now(); app.addLog("服务已启动")
	} else {
		app.status = "stopped"; app.shouldStop.Store(true); app.speedMbps = 0
		app.currentURL = ""; app.shouldSwitch.Store(false)
		app.cancelDownloadLocked(errUserStop)
		downloadTransport.CloseIdleConnections() // 立即释放空闲连接占用的 TLS 内存与 goroutine
		app.addLog("服务已停止")
	}
	app.stats.Enabled = nowRunning
	app.saveStats(); app.flushLogs()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"is_running": nowRunning})
}

// handleHistory 返回指定月份每日流量数据
func (app *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	month, err := strconv.Atoi(r.URL.Query().Get("month"))
	if err != nil || month < 1 || month > 12 { month = int(time.Now().Month()) }
	app.mu.Lock(); defer app.mu.Unlock()
	year := time.Now().Year()
	lastDay := time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.Local).Day()
	var totalBytes uint64
	days := make([]map[string]interface{}, 0, lastDay)
	for d := 1; d <= lastDay; d++ {
		dateStr := fmt.Sprintf("%04d-%02d-%02d", year, month, d)
		var b uint64
		if dateStr == app.stats.TodayDate { b = app.stats.TodayBytes } else { b = app.stats.Daily[dateStr] }
		totalBytes += b; days = append(days, map[string]interface{}{"day": d, "bytes": b})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"month": month, "month_total_bytes": totalBytes, "days": days})
}

// handleLogDates 返回所有可用日志日期列表
func (app *App) handleLogDates(w http.ResponseWriter, r *http.Request) {
	app.mu.Lock(); defer app.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(app.getLogDates())
}

// handleLogs 返回指定日期的日志条目，默认返回当日
func (app *App) handleLogs(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date != "" && !dateRegexp.MatchString(date) {
		http.Error(w, "Invalid date format", http.StatusBadRequest)
		return
	}
	app.mu.Lock(); defer app.mu.Unlock()
	var entries []LogEntry
	if date == "" || date == app.todayLogsDate { entries = app.todayLogs } else { entries = loadLogsFromFile(date) }
	if entries == nil { entries = []LogEntry{} }
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"entries": entries})
}

// testTransport 源探测专用传输层：继承默认参数并复用 TLS 1.2 RSA-GCM 兼容配置
var testTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = compatTLSConfig()
	t.ForceAttemptHTTP2 = true
	return t
}()

// testClient 源探测专用客户端：包级复用避免每次请求新建
var testClient = &http.Client{Timeout: 10 * time.Second, Transport: testTransport}

// handleTestURL 探测指定 URL 的可达性（GET + Range 只取 1 字节）。
// 测试结果同步更新 URL 状态：通过则 failed/unknown→normal（slow 不变）；失败则 normal/unknown→failed（slow/failed 不变）。
func (app *App) handleTestURL(w http.ResponseWriter, r *http.Request) {
	rawURL := r.URL.Query().Get("url")
	respondTest := func(ok bool) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": ok})
	}
	if rawURL == "" {
		respondTest(false)
		return
	}
	allowed, transient := isAllowedURL(rawURL)
	if !allowed {
		// DNS 瞬时失败不改持久化状态，避免一次网络抖动把源洗成 failed
		if !transient { app.applyTestResult(rawURL, false) }
		respondTest(false)
		return
	}
	req, err := http.NewRequest("GET", resolveURL(rawURL), nil)
	if err != nil {
		app.applyTestResult(rawURL, false)
		respondTest(false)
		return
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("User-Agent", userAgents[rand.Intn(len(userAgents))])
	resp, err := testClient.Do(req)
	if err != nil {
		app.applyTestResult(rawURL, false)
		respondTest(false)
		return
	}
	// 至多读取 1 字节即关闭，避免忽略 Range 的大文件接口（如 /shmfile/100）被整包读完导致超时误判失败
	var probeBuf [1]byte
	_, _ = resp.Body.Read(probeBuf[:])
	resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	app.applyTestResult(rawURL, ok)
	respondTest(ok)
}

// applyTestResult 根据测试结果更新单个 URL 的持久化状态
func (app *App) applyTestResult(rawURL string, ok bool) {
	app.mu.Lock()
	defer app.mu.Unlock()
	e := app.findURLEntry(rawURL)
	if e == nil { return }
	if ok {
		if e.Status == statusFailed || e.Status == statusUnknown { e.Status = statusNormal }
		// slow 不被批量测试洗白
	} else {
		if e.Status == statusNormal || e.Status == statusUnknown { e.Status = statusFailed }
		// slow/failed 不变
	}
	app.saveConfig()
}

// handleRestoreURL 手动将指定 URL 恢复为正常（slow/failed→normal，attempts 清零）
func (app *App) handleRestoreURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" { http.Error(w, "", 405); return }
	rawURL := r.URL.Query().Get("url")
	app.mu.Lock(); defer app.mu.Unlock()
	e := app.findURLEntry(rawURL)
	if e == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": false}); return
	}
	e.Status = statusNormal
	e.Attempts = 0
	delete(app.urlCooldown, rawURL)
	delete(app.zeroStallCounts, rawURL)
	app.saveConfig()
	app.addLog("手动恢复正常: " + rawURL)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handleConfig GET 返回当前配置，POST 更新配置
func (app *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		var cfg Config
		if json.NewDecoder(r.Body).Decode(&cfg) != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": "请求格式错误"})
			return
		}
		if err := validateConfig(cfg); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		app.mu.Lock()
		// URL 的 status/attempts 为服务端权威：保留当前服务端状态，仅新增 URL 标 unknown。
		// 避免前端陈旧快照覆盖运行时慢速/失败检测。
		oldEntries := make(map[string]URLEntry, len(app.config.URLs))
		for _, e := range app.config.URLs { oldEntries[e.URL] = e }
		for i := range cfg.URLs {
			if old, ok := oldEntries[cfg.URLs[i].URL]; ok {
				cfg.URLs[i].Status = old.Status
				cfg.URLs[i].Attempts = old.Attempts
			} else {
				cfg.URLs[i].Status = statusUnknown
				cfg.URLs[i].Attempts = 0
			}
		}
		app.config = cfg; app.fixConfig(); app.saveConfig()
		sleepInfo := fmt.Sprintf("休息 %d~%d 分钟", app.config.SleepMinMinutes, app.config.SleepMaxMinutes)
		if app.config.SleepDisabled { sleepInfo = "休息已禁用" }
		slowInfo := "慢速切换关闭"
		if app.config.MinSpeedMbps > 0 {
			slowInfo = fmt.Sprintf("慢速切换 %dMbps/占比 %d%%/最大 %d 次",
				app.config.MinSpeedMbps, app.config.SlowSwitchThreshold, app.config.SlowSwitchMaxAttempts)
		}
		app.addLog(fmt.Sprintf("配置已更新: %d Mbps, %s, %d~%d GB/天, %s-%s, %s, 允许公网: %v",
			app.config.SpeedLimitMbps, slowInfo, app.config.DailyQuotaMinGB, app.config.DailyQuotaMaxGB,
			app.config.ScheduleStart, app.config.ScheduleEnd,
			sleepInfo, app.config.AllowPublicAccess))
		if app.stats.TodayQuotaGB < app.config.DailyQuotaMinGB || app.stats.TodayQuotaGB > app.config.DailyQuotaMaxGB {
			app.rollTodayQuota()
		}
		app.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return
	}
	app.mu.Lock(); defer app.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(app.config)
}

// --- 安全工具 ---

// isPrivateIP 判断 IP 是否为私有/保留地址（RFC 1918、环回、链路本地、未指定地址等）
func isPrivateIP(ip net.IP) bool {
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, cidr := range privateCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// getRemoteIP 从请求中提取客户端 IP
func getRemoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// blockPublicMiddleware 公网访问拦截中间件，未开启公网访问时仅允许私有地址；
// 同时拒绝浏览器跨站请求（Sec-Fetch-Site: cross-site），防止恶意网页借局域网内
// 受害者浏览器 CSRF 修改配置/开启公网访问。非浏览器客户端不带该头，不受影响。
func (app *App) blockPublicMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		app.mu.Lock()
		allow := app.config.AllowPublicAccess
		app.mu.Unlock()
		if !allow {
			ip := net.ParseIP(getRemoteIP(r))
			if ip == nil || !isPrivateIP(ip) {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}
		next(w, r)
	}
}

// isAllowedURL 校验下载地址安全性：仅允许公网 HTTP(S)，防止 SSRF 攻击。
// transient=true 表示仅因 DNS 暂时失败无法判定，调用方不应据此持久化 failed 状态。
func isAllowedURL(rawURL string) (ok, transient bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false, false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, false
	}
	hostname := u.Hostname()
	if hostname == "" {
		return false, false
	}
	if hostname == "localhost" || hostname == "[::1]" {
		return false, false
	}
	ip := net.ParseIP(hostname)
	if ip != nil {
		return !isPrivateIP(ip), false
	}
	// DNS 解析后检查所有 IP，防止 DNS Rebinding 绕过（带 10s 超时，避免解析器异常导致阻塞）
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", hostname)
	if err != nil { return false, true }
	for _, ip := range ips {
		if isPrivateIP(ip) { return false, false }
	}
	return true, false
}

// --- 工具函数 ---

// formatBytes 字节量格式化为人类可读单位（B/MB/GB/TB）
func formatBytes(b uint64) string {
	switch {
	case b >= 1_000_000_000_000: return fmt.Sprintf("%.2f TB", float64(b)/1e12)
	case b >= 1_000_000_000:     return fmt.Sprintf("%.2f GB", float64(b)/1e9)
	case b >= 1_000_000:         return fmt.Sprintf("%.2f MB", float64(b)/1e6)
	default:                     return fmt.Sprintf("%d B", b)
	}
}

// formatDurationBrief 时长格式化为简短中文描述（秒 / 分钟 / 分秒）
func formatDurationBrief(d time.Duration) string {
	sec := int(d.Round(time.Second).Seconds())
	if sec < 60 { return fmt.Sprintf("%d 秒", sec) }
	if sec%60 == 0 { return fmt.Sprintf("%d 分钟", sec/60) }
	return fmt.Sprintf("%d 分 %d 秒", sec/60, sec%60)
}

// --- 启动入口 ---

// main 初始化应用、恢复状态、注册路由、启动 HTTP 服务
func main() {
	setLowPriority()

	os.MkdirAll(dataDir, 0755)
	os.MkdirAll(logsDir, 0755)

	app := &App{
		status:        "stopped",
		speedHistory:  make([]float64, 0, 60),
		todayLogsDate: time.Now().Format("2006-01-02"),
	}

	app.loadConfig()
	app.loadStats()

	// 旧版整文件日志先迁移为 JSONL 追加格式，再加载当日条目
	app.migrateLegacyTodayLog()
	if entries := loadLogsFromFile(app.todayLogsDate); entries != nil {
		app.todayLogs = entries
	}

	if app.stats.TodayQuotaGB <= 0 {
		app.rollTodayQuota()
	}

	// 恢复上次运行状态
	if app.stats.Enabled {
		app.isRunning.Store(true)
		app.shouldStop.Store(false)
		app.status = "running"
		app.startedAt = time.Now()
		app.addLog("程序启动，自动恢复上次运行状态")
	} else {
		app.addLog("DownOnly 初始化完成")
	}

	go app.downloadWorker()
	go app.speedTracker()
	go app.autoSaver()
	go app.slowSwitchJudge()

	http.HandleFunc("/", app.blockPublicMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" { http.NotFound(w, r); return }
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	}))
	http.HandleFunc("/api/status", app.blockPublicMiddleware(app.handleStatus))
	http.HandleFunc("/api/toggle", app.blockPublicMiddleware(app.handleToggle))
	http.HandleFunc("/api/history", app.blockPublicMiddleware(app.handleHistory))
	http.HandleFunc("/api/log_dates", app.blockPublicMiddleware(app.handleLogDates))
	http.HandleFunc("/api/logs", app.blockPublicMiddleware(app.handleLogs))
	http.HandleFunc("/api/config", app.blockPublicMiddleware(app.handleConfig))
	http.HandleFunc("/api/test_url", app.blockPublicMiddleware(app.handleTestURL))
	http.HandleFunc("/api/restore_url", app.blockPublicMiddleware(app.handleRestoreURL))

	http.HandleFunc("/vendor/chart.umd.js", app.blockPublicMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=604800")
		w.Write(chartJS)
	}))

	http.HandleFunc("/icons/", app.blockPublicMiddleware(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/icons/")
		if name == "" || strings.Contains(name, "..") || strings.Contains(name, "/") {
			http.NotFound(w, r); return
		}
		data, err := iconsFS.ReadFile("icons/" + name)
		if err != nil { http.NotFound(w, r); return }
		ct := "image/svg+xml"
		if strings.HasSuffix(name, ".png") { ct = "image/png" }
		if strings.HasSuffix(name, ".jpg") || strings.HasSuffix(name, ".jpeg") { ct = "image/jpeg" }
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write(data)
	}))

	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
		<-c
		fmt.Println("\n正在保存数据...")
		app.mu.Lock()
		delta := app.bytesAccumulator.Swap(0)
		app.stats.TodayBytes += delta
		app.addLog("收到退出信号，正在保存")
		app.saveStats()
		app.closeLogFile()
		app.mu.Unlock()
		os.Exit(0)
	}()

	port := "8080"
	if len(os.Args) > 1 { port = os.Args[1] }
	fmt.Printf("DownOnly 已启动 → http://0.0.0.0:%s\n", port)
	srv := &http.Server{
		Addr:         "0.0.0.0:" + port,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 0, // 下载接口需要长时间写入
		IdleTimeout:  120 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}