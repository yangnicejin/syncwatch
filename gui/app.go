//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// AppVersion 显示在设置面板底部；发版时与 打包.bat 的文件名一起改。
const AppVersion = "v1.0.4"

// App 是暴露给前端的方法集合。
// 前端不拼协议消息、不直接操作 mpv，所有动作都从这里进。
type App struct {
	ctx context.Context

	mu       sync.Mutex
	loading  bool
	mainHWND uintptr
	hostHWND uintptr
	player   *Player
	sync     *SyncClient
	full     bool

	cfg       Config
	lastPos   float64
	lastDur   float64
	isPaused  bool
	volume    float64
	roomState string // 已应用到播放器的房间状态，用于识别回声
	roomCode  string
	connState string // idle / connecting / connected / reconnecting / disconnected
	fileSent  bool
	videoName string
	videoSize int64
	videoDur  float64
	videoHash string // Issue #18：本地片源 Quick Hash（LoadVideo 时算好，随 fileInfo 上送）

	// Issue #18：房间级校验信息（来自 hello / members），供双拦截与界面展示。
	// 一旦房间有参考片源（refHash != "" || refDuration > 0），只要任一在线成员
	// fileMatch != "ok"，本地就不允许起播 / 不允许跟随远端播放。
	verifyHost  string
	verifyMode  string
	refFile     string
	refSize     int64
	refDuration float64
	refHash     string
	roomMembers []MemberInfo
	selfName    string // 本次连接使用的昵称（识别"自己"那一行 <-> 房主）

	// Issue #16 房内换片：房间片源世代与最近一次切换者（来自 joined / members 事件）。
	// 决定"用户选片时发 switchVideo 还是 fileInfo"（见 shouldInitiateSwitchLocked）。
	// fileInfoPending 表示最近一次上报（switchVideo 或 fileInfo）只带了 duration=0
	// 这类不完整信息，等 mpv 读出真实时长后必须再补发一次 fileInfo（即使 fileSent 已为 true）。
	videoEpoch      int
	refSwitcher     string
	fileInfoPending bool
	// switchToken 最近一次 switchVideoPath 的换片身份（路径 + 当前世代），用于过滤
	// 换片后旧片残留 duration 事件（不匹配的 duration 只更新时长，不触发 fileInfo 上报）。
	switchToken *activeSwitchToken

	// v1.0 语音：最近一次 hello 透传下来的 LiveKit 接入信息（受 mu 保护）。
	// 只是转交给前端的凭据，不做任何本地校验/落盘。
	voiceURL   string
	voiceToken string

	// quitting 表示"用户确实要退出进程"（托盘菜单「退出程序」）。
	// 只有它为 true 时 beforeClose 才放行，否则关窗一律隐藏到托盘继续运行（issue #10）。
	quitting bool

	// joinAction 是本次进房意图（create / join，Issue #17），用于把服务端的 joinError
	// 翻译成对用户友好的提示（房间已存在 / 房间不存在 / 房间名非法…）。
	joinAction string

	// emit 是界面事件的统一出口（Issue #18）：生产环境为 wailsruntime.EventsEmit，
	// 测试里可替换成捕获替身。Wails 的 runtime 在没有生命周期 ctx 时会 log.Fatalf，
	// 统一出口让校验/拦截逻辑的纯逻辑测试不必伪造 Wails 上下文。
	emit func(event string, data ...interface{})
}

// emitEvent 向界面推送一条事件：未注入替身时走 Wails runtime；ctx 为空（单元测试）时丢弃。
func (a *App) emitEvent(name string, data ...interface{}) {
	if a.emit != nil {
		a.emit(name, data...)
		return
	}
	if a.ctx == nil {
		return
	}
	wailsruntime.EventsEmit(a.ctx, name, data...)
}

// 配置缺省值。单独列成常量，normalizeConfig 与测试都用它，避免散落数字。
const (
	DefaultVoiceGainPct = 100 // 对方语音音量 100%
	MaxVoiceGainPct     = 200 // 上限 200%（需求上限）

	// DefaultCloseToTray 关窗即隐藏到系统托盘、进程继续运行（issue #10 的期望行为）。
	// 想"关窗就退出"的用户在设置里关掉这个开关即可（值会落盘）。
	DefaultCloseToTray = true
)

// Config 持久化在 %APPDATA%\SyncWatch\config.json，不含任何密码。
//
// v1.0 新增的四个字段用指针：
//   - nil  = "这次调用没提供该字段"（旧客户端、旧 config.json、前端的局部保存都走这条），
//     SaveConfig 会保留当前值而不是覆盖成零值；
//   - 非 nil 才有语义，因此 0%（静音对方）/ false（关 ducking）/ ""（系统默认设备）
//     这些"合法零值"能被正确保存 —— 用裸 int/bool 无法区分"没给"与"给了零"，
//     这正是设计 §3.6 要解决的兼容问题。
type Config struct {
	Server    string `json:"server"`
	Name      string `json:"name"`
	LastVideo string `json:"lastVideo"`

	// —— v1.0 新增 ——
	VoiceGainPct    *int    `json:"voiceGainPct,omitempty"`    // 0..200，缺省 100
	Ducking         *bool   `json:"ducking,omitempty"`         // 缺省 true（PRD §5.4 默认开）
	MicDeviceId     *string `json:"micDeviceId,omitempty"`     // "" = 系统默认
	SpeakerDeviceId *string `json:"speakerDeviceId,omitempty"` // "" = 系统默认

	// —— v1.0.1 新增（issue #9 / #10）——
	// AlwaysOnTop 缺省 false；CloseToTray 缺省 true（关窗=最小化到托盘继续运行）。
	// 同样用指针：false 是合法值，必须能和"这次没传这个字段"区分开。
	AlwaysOnTop *bool `json:"alwaysOnTop,omitempty"`
	CloseToTray *bool `json:"closeToTray,omitempty"`
}

// normalizeConfig 补齐缺省值并做范围收敛。读配置之后、存配置之前都必须调用一次。
//
// 兼容目标：只有 server/name/lastVideo 的旧 config.json 读进来后
// 得到 VoiceGainPct=100、Ducking=true、两个 deviceId=""，且不崩。
func normalizeConfig(c *Config) {
	if c == nil {
		return
	}
	c.Server = normalizeServer(c.Server)
	c.Name = strings.TrimSpace(c.Name)
	c.LastVideo = strings.TrimSpace(c.LastVideo)

	if c.VoiceGainPct == nil {
		v := DefaultVoiceGainPct
		c.VoiceGainPct = &v
	} else {
		v := *c.VoiceGainPct
		if v < 0 {
			v = 0
		}
		if v > MaxVoiceGainPct {
			v = MaxVoiceGainPct
		}
		c.VoiceGainPct = &v
	}
	if c.Ducking == nil {
		b := true
		c.Ducking = &b
	}
	if c.MicDeviceId == nil {
		s := ""
		c.MicDeviceId = &s
	}
	if c.SpeakerDeviceId == nil {
		s := ""
		c.SpeakerDeviceId = &s
	}
	if c.AlwaysOnTop == nil {
		b := false
		c.AlwaysOnTop = &b
	}
	if c.CloseToTray == nil {
		b := DefaultCloseToTray
		c.CloseToTray = &b
	}
}

// voiceGainPct 取当前音量百分比（nil 时用缺省值）。
func (c Config) voiceGainPct() int {
	if c.VoiceGainPct == nil {
		return DefaultVoiceGainPct
	}
	return *c.VoiceGainPct
}

// ducking 取当前 ducking 开关（nil 时按默认开）。
func (c Config) ducking() bool {
	if c.Ducking == nil {
		return true
	}
	return *c.Ducking
}

// alwaysOnTop 取窗口置顶开关（nil 时按默认关）。
func (c Config) alwaysOnTop() bool {
	if c.AlwaysOnTop == nil {
		return false
	}
	return *c.AlwaysOnTop
}

// closeToTray 取"关窗最小化到托盘"开关（nil 时按默认开，见 DefaultCloseToTray）。
func (c Config) closeToTray() bool {
	if c.CloseToTray == nil {
		return DefaultCloseToTray
	}
	return *c.CloseToTray
}

func NewApp() *App { return &App{connState: "idle", volume: 100} }

// logf 把诊断信息写到 %TEMP%\syncwatch-gui.log。
// GUI 程序没有控制台，出问题时这是唯一能看到内部状态的地方。
func logf(format string, a ...interface{}) {
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "syncwatch-gui.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, time.Now().Format("15:04:05.000 ")+format+"\n", a...)
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	a.cfg = loadConfig()

	// 调试 / 自动化模式（设置了 SYNCWATCH_AUTO_VIDEO）不读也不写用户配置：
	// 以前这条路径会 SaveConfig 一个 127.0.0.1 进去，分发包自带 server.txt
	// 的公网地址被它顶掉，用户打开就只连到本机，于是"两台电脑互相看不到"。
	if a.debugMode() {
		a.cfg = Config{}
		if v := os.Getenv("SYNCWATCH_SERVER"); v != "" {
			a.cfg.Server = normalizeServer(v)
		} else {
			a.cfg.Server = "127.0.0.1:18998"
		}
		normalizeConfig(&a.cfg) // 语音字段也要有缺省值，否则 GetConfig() 会返回 null
		logf("调试模式: 忽略并禁用配置文件，server=%s", a.cfg.Server)
		return
	}

	// 分发包可以在 exe 同目录放一个 server.txt 预置服务器地址，
	// 这样把包发给朋友，对方打开就能连，不用手填。
	// 用户自己在设置里改过的地址（config.json）优先级更高。
	fileServer := readServerFile()

	a.cfg.Server = normalizeServer(a.cfg.Server)
	switch {
	case a.cfg.Server == "" && fileServer != "":
		a.cfg.Server = fileServer
		logf("服务器地址取自 server.txt: %s", fileServer)
	case isLoopbackAddr(a.cfg.Server) && fileServer != "" && !isLoopbackAddr(fileServer):
		// v0.5.1 修：历史版本的调试入口会把 127.0.0.1 写进 config.json，
		// 而 config 的优先级高于 server.txt —— 于是分发包明明带着公网地址，
		// 用户却连到了自己机器上的服务端。两个人各自在"自己的服务器"上
		// 建了同名房间，表现就是"都显示已连接，却互相看不到、操作也传不过去"。
		// 这里做一次自愈：配置是回环地址、而分发包给了公网地址时，改用后者。
		logf("配置里的 %s 是回环地址（只有本机能连），改用 server.txt 的 %s", a.cfg.Server, fileServer)
		a.cfg.Server = fileServer
		if err := saveConfigFile(a.cfg); err != nil {
			logf("回写配置失败: %v", err)
		}
	}
	logf("启动: version=%s server=%q name=%q", AppVersion, a.cfg.Server, a.cfg.Name)
}

// debugMode 判断是否处于自动化联调运行（环境变量由联调脚本设置）。
func (a *App) debugMode() bool { return os.Getenv("SYNCWATCH_AUTO_VIDEO") != "" }

// readServerFile 读 exe 同目录的 server.txt（一行 host:port）。
func readServerFile() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "server.txt"))
	if err != nil {
		return ""
	}
	return normalizeServer(string(b))
}

// normalizeServer 统一地址写法：容忍用户把 ws:// 或 /ws 一起粘进来。
func normalizeServer(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"ws://", "wss://", "http://", "https://"} {
		if len(s) >= len(p) && strings.EqualFold(s[:len(p)], p) {
			s = s[len(p):]
			break
		}
	}
	s = strings.TrimSuffix(s, "/ws")
	s = strings.TrimSuffix(s, "/")
	return strings.TrimSpace(s)
}

// isLoopbackAddr 判断是不是"只有本机能连"的地址。
// 填成这种地址时，朋友永远连不上，界面要明确警告。
func isLoopbackAddr(addr string) bool {
	addr = normalizeServer(addr)
	if addr == "" {
		return false
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

// Version 供界面显示（设置面板底部）。
func (a *App) Version() string { return AppVersion }

// domReady 在页面加载完成后执行：此时 Wails 主窗口一定存在。
func (a *App) domReady(ctx context.Context) {
	a.mu.Lock()
	a.mainHWND = findAppWindow()
	found := a.mainHWND != 0
	ontop := a.cfg.alwaysOnTop()
	a.mu.Unlock()

	// issue #9：置顶状态跨重启保留 —— 窗口一就绪就把上次的选择套上去。
	if ontop {
		wailsruntime.WindowSetAlwaysOnTop(ctx, true)
	}

	// issue #10：系统托盘（「显示主窗口 / 退出程序」）。见 tray_windows.go。
	// 托盘只是"后台常驻"的入口，起不来也不能影响播放，所以失败只记日志。
	startTray(a.ShowMainWindow, a.RequestQuit)

	logf("domReady: mainHWND=%d mpv=%q alwaysOnTop=%v", a.mainHWND, findMpv(), ontop)
	wailsruntime.EventsEmit(ctx, "host:ready", map[string]interface{}{
		"hwnd": found,
		"mpv":  findMpv() != "",
	})

}

// beforeClose 在用户点关闭按钮 / 系统要求关闭时被调用（Wails OnBeforeClose）。
//
// issue #10：默认**不退出** —— 把窗口藏到系统托盘，进程继续在后台跑
// （房间连接、语音通话、播放同步都不中断），从托盘「显示主窗口」随时恢复。
// 只有两种情况放行退出：
//   - 用户在托盘菜单点了「退出程序」（RequestQuit 把 quitting 置为 true）；
//   - 用户在设置里关掉了「关闭窗口后最小化到托盘」（closeToTray=false）。
//
// 托盘图标没起来时也不隐藏窗口：否则窗口藏了又没有恢复入口，用户只能去任务管理器杀进程。
func (a *App) beforeClose(ctx context.Context) (prevent bool) {
	if !a.shouldHideOnClose() {
		logf("退出: 关闭主窗口（closeToTray=%v quitting=%v）", a.cfgCloseToTray(), a.isQuitting())
		return false
	}
	if !trayAvailable() {
		logf("托盘不可用：本次关闭直接退出进程（避免窗口藏起来后没有恢复入口）")
		return false
	}
	logf("关闭主窗口 → 隐藏到托盘，进程继续后台运行")
	if ctx != nil {
		wailsruntime.WindowHide(ctx)
	}
	trayBalloon("一起看仍在后台运行", "右键托盘图标可「显示主窗口」或「退出程序」")
	return true
}

// shouldHideOnClose 是 beforeClose 的纯判定部分（不碰 Win32 / 不碰 runtime），
// 便于单测：配置开了「关窗最小化到托盘」且用户没点「退出程序」时才隐藏。
func (a *App) shouldHideOnClose() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.closeToTray() && !a.quitting
}

// shutdown 在进程真正退出前被调用（Wails OnShutdown）：把 mpv、同步连接、托盘一次性清干净。
// 少了这一步，隐藏到托盘后直接退出的路径会残留一个没人管的 mpv.exe。
func (a *App) shutdown(ctx context.Context) {
	logf("退出: 释放播放器与托盘")
	a.stopSync()
	a.StopVideo()
	stopTray()

	a.mu.Lock()
	host := a.hostHWND
	a.hostHWND = 0
	a.mu.Unlock()
	if host != 0 {
		destroyMpvHost(host)
	}
}

// cfgCloseToTray / isQuitting 只给日志用，避免在日志里长时间持锁。
func (a *App) cfgCloseToTray() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.closeToTray()
}

func (a *App) isQuitting() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.quitting
}

// SetAlwaysOnTop 窗口置顶开关（issue #9）。
// 立即作用于窗口并落盘，重启后由 domReady 还原；返回值是应用后的状态，供前端对齐。
func (a *App) SetAlwaysOnTop(on bool) bool {
	a.mu.Lock()
	v := on
	a.cfg.AlwaysOnTop = &v
	saved := a.cfg
	a.mu.Unlock()
	normalizeConfig(&saved)

	if a.ctx != nil {
		wailsruntime.WindowSetAlwaysOnTop(a.ctx, on)
	}
	logf("窗口置顶: %v", on)
	if a.debugMode() {
		return on // 联调模式只改内存，不落盘
	}
	if err := saveConfigFile(saved); err != nil {
		logf("保存置顶状态失败: %v", err)
	}
	return on
}

// ShowMainWindow 从托盘恢复主窗口（托盘左键双击 / 菜单「显示主窗口」走这里）。
// Wails 的 WindowShow 内部会 ShowWindow + SetForegroundWindow + SetFocus，
// 所以隐藏的窗口能回到前台，不需要我们再调一遍 Win32（也就不会碰掉置顶状态）。
func (a *App) ShowMainWindow() {
	if a.ctx == nil {
		return
	}
	wailsruntime.WindowShow(a.ctx)
	logf("从托盘恢复主窗口")
}

// RequestQuit 彻底退出程序（托盘菜单「退出程序」走这里，前端也复用它）。
// 必须先置 quitting：Wails 的 runtime.Quit 同样会过一遍 OnBeforeClose，
// 不置位的话会被自己拦下来，表现成"点了退出没反应"。
func (a *App) RequestQuit() {
	a.mu.Lock()
	a.quitting = true
	a.mu.Unlock()
	logf("退出: 用户请求退出程序")
	if a.ctx != nil {
		wailsruntime.Quit(a.ctx)
	}
}

// HideToTray 主动隐藏到托盘（前端需要时也能用，与点关闭按钮等价）。
func (a *App) HideToTray() {
	if a.ctx != nil {
		wailsruntime.WindowHide(a.ctx)
	}
}

// LogMsg 让前端把关键节点写进同一份日志，便于定位"界面没反应"这类问题。
func (a *App) LogMsg(s string) { logf("[ui] %s", s) }

// DebugIntent 仅供自动化联调：从环境变量读取"自动载片 + 自动进房"的意图。
// 正常使用不会设置这些变量，所以对用户没有影响。
func (a *App) DebugIntent() map[string]string {
	a.mu.Lock()
	server := a.cfg.Server
	a.mu.Unlock()
	return map[string]string{
		"video":  os.Getenv("SYNCWATCH_AUTO_VIDEO"),
		"room":   os.Getenv("SYNCWATCH_AUTO_ROOM"),
		"name":   os.Getenv("SYNCWATCH_AUTO_NAME"),
		"server": server,
		"seek":   os.Getenv("SYNCWATCH_AUTO_SEEK"),
		"toggle": os.Getenv("SYNCWATCH_AUTO_TOGGLE"),
	}
}

// ---------- 窗口中的视频区 ----------

// SetVideoRect 由前端在布局变化时调用，把视频区的位置告诉 Go。
// 前端传 CSS 像素 + 视口尺寸，Go 按客户区物理像素等比换算，天然兼容各种 DPI。
func (a *App) SetVideoRect(x, y, w, h, vw, vh float64) {
	a.mu.Lock()
	main := a.mainHWND
	a.mu.Unlock()

	if main == 0 {
		main = findAppWindow()
		if main != 0 {
			a.mu.Lock()
			a.mainHWND = main
			a.mu.Unlock()
		}
	}
	if main == 0 || vw <= 0 || vh <= 0 || w <= 0 || h <= 0 {
		return
	}
	cw, ch := clientSize(main)
	if cw == 0 || ch == 0 {
		return
	}
	sx := float64(cw) / vw
	sy := float64(ch) / vh
	px, py := int(x*sx+.5), int(y*sy+.5)
	pw, ph := int(w*sx+.5), int(h*sy+.5)

	a.mu.Lock()
	if a.hostHWND == 0 {
		a.hostHWND = createMpvHost(main, px, py, pw, ph)
		hwnd := a.hostHWND
		a.mu.Unlock()
		if hwnd == 0 {
			a.emitEvent("host:error", "创建播放器宿主窗口失败")
			return
		}
		logf("创建 mpv 宿主: hwnd=%d rect=(%d,%d) %dx%d", hwnd, px, py, pw, ph)
		a.emitEvent("host:hostready", nil)
		return
	}
	host := a.hostHWND
	a.mu.Unlock()
	moveMpvHost(host, px, py, pw, ph)
}

func (a *App) ShowVideoHost(show bool) {
	a.mu.Lock()
	host := a.hostHWND
	a.mu.Unlock()
	if host != 0 {
		showMpvHost(host, show)
	}
}

// ---------- 配置 ----------

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "SyncWatch", "config.json")
}

func loadConfig() Config {
	var c Config
	data, err := os.ReadFile(configPath())
	if err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			// 文件损坏/非 JSON：按默认值启动，绝不因为配置坏了打不开程序
			logf("配置文件解析失败（按默认值启动）: %v", err)
			c = Config{}
		}
	}
	normalizeConfig(&c)
	return c
}

func saveConfigFile(c Config) error {
	normalizeConfig(&c) // 存盘前再归一化一次，保证文件里字段齐全、取值合法
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(), data, 0o644)
}

func (a *App) GetConfig() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *App) SaveConfig(c Config) error {
	a.mu.Lock()
	if c.Server != "" {
		a.cfg.Server = normalizeServer(c.Server)
	}
	if c.Name != "" {
		a.cfg.Name = c.Name
	}
	if c.LastVideo != "" {
		a.cfg.LastVideo = c.LastVideo
	}
	// 语音字段：nil = 本次调用没提，保留现值；非 nil 才覆盖（含 0% / false / "" 这些合法零值）
	if c.VoiceGainPct != nil {
		v := *c.VoiceGainPct
		if v < 0 {
			v = 0
		}
		if v > MaxVoiceGainPct {
			v = MaxVoiceGainPct
		}
		a.cfg.VoiceGainPct = &v
	}
	if c.Ducking != nil {
		b := *c.Ducking
		a.cfg.Ducking = &b
	}
	if c.MicDeviceId != nil {
		s := *c.MicDeviceId
		a.cfg.MicDeviceId = &s
	}
	if c.SpeakerDeviceId != nil {
		s := *c.SpeakerDeviceId
		a.cfg.SpeakerDeviceId = &s
	}
	if c.AlwaysOnTop != nil {
		b := *c.AlwaysOnTop
		a.cfg.AlwaysOnTop = &b
	}
	if c.CloseToTray != nil {
		b := *c.CloseToTray
		a.cfg.CloseToTray = &b
	}
	normalizeConfig(&a.cfg)
	saved := a.cfg
	a.mu.Unlock()

	logf("保存配置: server=%q name=%q voiceGainPct=%d ducking=%v micDevice=%q speakerDevice=%q alwaysOnTop=%v closeToTray=%v",
		saved.Server, saved.Name, saved.voiceGainPct(), saved.ducking(),
		*saved.MicDeviceId, *saved.SpeakerDeviceId, saved.alwaysOnTop(), saved.closeToTray())
	if a.debugMode() {
		return nil // 联调模式只改内存，不落盘
	}
	return saveConfigFile(saved)
}

// PingServer 检查服务器是否可达。
// 只打 GET /health，不再 join 一个临时房间——
// 老实现每次点"测试连接"都会在服务器上留下一个空房间（15 分钟后才回收）。
func (a *App) PingServer(server string) map[string]interface{} {
	server = normalizeServer(server)
	if server == "" {
		return map[string]interface{}{"ok": false, "message": "未填写服务器地址"}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	resp, err := client.Get("http://" + server + "/health")
	if err != nil {
		return map[string]interface{}{"ok": false, "message": "连接失败：" + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	ms := time.Since(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		return map[string]interface{}{"ok": false, "message": fmt.Sprintf("服务器返回 HTTP %d", resp.StatusCode)}
	}
	msg := fmt.Sprintf("连接正常（%d ms）", ms)
	if isLoopbackAddr(server) {
		msg += "。注意：这是本机回环地址，只有这台电脑能连，朋友连不上"
	}
	return map[string]interface{}{
		"ok": true, "ms": ms, "message": msg,
		"loopback": isLoopbackAddr(server),
		"body":     strings.TrimSpace(string(body)),
	}
}

// ---------- 视频 ----------

func (a *App) ChooseVideo() (map[string]interface{}, error) {
	path, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "选择要一起看的视频",
		Filters: []wailsruntime.FileFilter{
			{DisplayName: "视频文件", Pattern: "*.mp4;*.mkv;*.avi;*.rmvb;*.mov;*.flv;*.wmv;*.ts;*.m2ts;*.webm;*.mpg;*.mpeg;*.m4v"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil
	}
	return a.LoadVideo(path)
}

// LoadVideo 启动嵌入播放器并加载视频（此时还没进房间）。
func (a *App) LoadVideo(path string) (map[string]interface{}, error) {
	a.mu.Lock()
	if a.loading {
		a.mu.Unlock()
		return nil, fmt.Errorf("正在加载上一个视频，请稍候")
	}
	a.loading = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.loading = false
		a.mu.Unlock()
	}()

	if path == "" {
		return nil, fmt.Errorf("未指定视频文件")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("文件不存在或无法访问：%s", filepath.Base(path))
	}
	mpv := findMpv()
	if mpv == "" {
		return nil, fmt.Errorf("未找到 mpv.exe，请把它放到程序目录的 mpv 子目录下")
	}

	a.mu.Lock()
	host := a.hostHWND
	main := a.mainHWND
	a.mu.Unlock()

	// 选片发生在首页/表单页，此时播放页还没渲染，宿主窗口尚不存在。
	// 先建一个 1x1 的隐藏宿主把 mpv 拉起来，等进入播放页再由 SetVideoRect 摆正。
	if host == 0 {
		if main == 0 {
			main = findAppWindow()
		}
		if main != 0 {
			host = createMpvHost(main, 0, 0, 1, 1)
			if host != 0 {
				a.mu.Lock()
				a.hostHWND = host
				a.mu.Unlock()
				showMpvHost(host, false)
				logf("预创建隐藏宿主: hwnd=%d", host)
			}
		}
	}
	if host == 0 {
		return nil, fmt.Errorf("播放区域尚未就绪，请稍后重试")
	}

	a.StopVideo()

	p := newPlayer(
		func(name string, v interface{}) { a.onPlayerEvent(name, v) },
		func() { a.emitEvent("player:exited", nil) },
	)
	if err := p.Start(mpv, path, host); err != nil {
		logf("Player.Start 失败: %v", err)
		return nil, err
	}

	// Issue #18：Quick Hash 只采样 3×64KiB（小文件整读），毫秒级完成，
	// 放在 mpv 启动之后、发布新 player 之前算好，随 fileInfo 一起上送。
	// 哈希失败不影响播放：留空哈希等价于"未上报"，严格模式下服务端会判 mismatch 并拦住起播。
	hashStart := time.Now()
	videoHash, hashSize, hashErr := computeQuickHash(path)
	if hashErr != nil {
		logf("QuickHash 失败（将不上报哈希）: %v", hashErr)
		videoHash = ""
	}

	a.mu.Lock()
	a.player = p
	a.lastPos, a.lastDur, a.isPaused = 0, 0, true
	a.videoName = filepath.Base(path)
	a.videoSize = st.Size()
	if hashSize > 0 {
		a.videoSize = hashSize
	}
	a.videoDur = 0 // 换片后等待新 mpv 的 duration 事件，不能复用上一部影片的时长
	a.videoHash = videoHash
	a.fileSent = false
	a.fileInfoPending = false
	a.mu.Unlock()

	showMpvHost(host, false) // 由播放页的 ShowVideoHost(true) 决定何时露出

	logf("LoadVideo: %s size=%d hash=%s cost=%s", filepath.Base(path), a.videoSize, videoHash, time.Since(hashStart))
	info := map[string]interface{}{
		"path": path,
		"name": filepath.Base(path),
		"size": st.Size(),
		"ext":  filepath.Ext(path),
		"hash": videoHash,
	}
	a.emitEvent("player:loaded", info)
	return info, nil
}

// videoFileFilters 视频选择对话框的过滤器（ChooseVideo 与 SwitchVideo 共用同一套）。
var videoFileFilters = []wailsruntime.FileFilter{
	{DisplayName: "视频文件", Pattern: "*.mp4;*.mkv;*.avi;*.rmvb;*.mov;*.flv;*.wmv;*.ts;*.m2ts;*.webm;*.mpg;*.mpeg;*.m4v"},
	{DisplayName: "所有文件", Pattern: "*.*"},
}

// SwitchVideo 房内换片（Issue #16）：弹出文件选择框选一个新视频，在**不离开房间、不断开语音**
// 的前提下把 mpv 换到新片（走 IPC loadfile，不重启 mpv），并按客户端决策规则通知房间：
//   - switchVideo：用户主动发起换片（成为房间新参考、videoEpoch++、房间 paused@0、通知其他人重选）；
//   - fileInfo：自己当前 pending/mismatch 且参考是别人建的（对齐房间已有参考，不打扰其他人）。
//
// 用户取消对话框时直接返回 nil，播放/房间/语音一切照旧。
func (a *App) SwitchVideo() error {
	if a.ctx == nil {
		return fmt.Errorf("界面尚未就绪，无法打开文件选择框")
	}
	path, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title:   "选择要切换的视频（不会离开房间，语音不断开）",
		Filters: videoFileFilters,
	})
	if err != nil {
		return err
	}
	if path == "" {
		return nil // 用户取消：什么都不做，播放/房间/语音保持原样
	}
	return a.switchVideoPath(path)
}

// activeSwitchToken 表示某一次换片的"身份"（a.mu 保护）：换片后 mpv 的 duration 事件
// 到达时只认这个身份，避免旧片残留的 duration 事件被误当成新片的时长上报。
type activeSwitchToken struct {
	path    string
	epoch   int
	freshMP bool // mpv 是换了进程（回退路径）还是沿用旧进程
}

// switchVideoPath 是 SwitchVideo 去掉文件对话框后的可测试核心。
// 调用方：SwitchVideo（已选好路径）。Release / 语音 / 房间连接全程不碰。
func (a *App) switchVideoPath(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("文件不存在或无法访问：%s", filepath.Base(path))
	}
	name := filepath.Base(path)
	size := st.Size()

	// Quick Hash 与 LoadVideo 同一套算法（3×64KiB 采样，毫秒级）；失败留空（等价于未上报哈希）。
	videoHash, hashSize, hashErr := computeQuickHash(path)
	if hashErr != nil {
		logf("QuickHash 失败（将不上报哈希）: %v", hashErr)
		videoHash = ""
	}
	if hashSize > 0 {
		size = hashSize
	}

	// ---- 决策：发 switchVideo 还是 fileInfo（必须在更新本地状态之前按当前房间状态判定）----
	a.mu.Lock()
	initiate := a.shouldInitiateSwitchLocked()
	inRoom := a.sync != nil && a.connState == "connected"
	a.mu.Unlock()

	// ---- 换 mpv 媒体：优先走 IPC loadfile（不重启 mpv / 同窗口 / 不闪屏）----
	a.mu.Lock()
	p := a.player
	host := a.hostHWND
	a.mu.Unlock()

	freshMP := false
	loadOK := false
	if p != nil {
		if err := p.LoadFile(path); err != nil {
			logf("SwitchVideo: IPC loadfile 失败（%v），回退为重启 mpv", err)
		} else {
			loadOK = true
		}
	}
	if !loadOK {
		// 播放器还没起来（或 IPC 已失效）：干净地起一个 mpv，行为与 LoadVideo 一致。
		if err := a.restartPlayerForSwitch(path, &host); err != nil {
			return err
		}
		freshMP = true
	}

	// ---- 更新本地片源状态（标题 / UI / 时长等新 mpv 事件）----
	a.mu.Lock()
	a.videoName = name
	a.videoSize = size
	a.videoHash = videoHash
	a.videoDur = 0
	a.lastPos, a.lastDur = 0, 0
	a.isPaused = true
	a.fileSent = false
	// duration=0 时先标"待补报"；mpv 的 duration 事件到达后会再发一次 fileInfo 补上真实时长。
	a.fileInfoPending = true
	a.switchToken = &activeSwitchToken{path: path, epoch: a.videoEpoch, freshMP: freshMP}
	sc := a.sync
	a.mu.Unlock()

	a.emitEvent("player:loaded", map[string]interface{}{
		"path": path,
		"name": name,
		"size": size,
		"ext":  filepath.Ext(path),
		"hash": videoHash,
	})
	a.emitEvent("player:paused", true)

	// ---- 立即通知房间（只发协议消息，绝不离开房间、绝不断开语音）----
	if sc != nil && inRoom {
		if initiate {
			if err := sc.SwitchVideo(name, size, 0, videoHash); err != nil {
				logf("SwitchVideo: 发送 switchVideo 失败（保留本地已切换的播放器）: %v", err)
			}
		} else {
			// 对齐已有参考：不重置房间、不递增世代，只把本成员的片源报上去（pending → ok/mismatch）。
			// duration=0 时 SetFileInfo 本身不发（不进 lastFile 缓存），等 duration 事件补发即可。
			if sc.SetFileInfo(name, size, 0, videoHash) {
				a.mu.Lock()
				a.fileSent = true
				a.fileInfoPending = false
				a.mu.Unlock()
			}
		}
	}
	// 不在房间 / 没有同步连接时只换本地播放器：不涉及任何房间协议。
	logf("SwitchVideo: %s size=%d hash=%s initiate=%v inRoom=%v ipc=%v", name, size, videoHash, initiate, inRoom, loadOK)
	return nil
}

// restartPlayerForSwitch 在 mpv 未就绪（或 IPC loadfile 失败）时换片回退路径：
// 只重建播放器进程，不碰同步连接 / 语音 / 房间状态。返回的 host 用于把新 mpv 嵌进宿主窗口。
func (a *App) restartPlayerForSwitch(path string, host *uintptr) error {
	mpv := findMpv()
	if mpv == "" {
		return fmt.Errorf("未找到 mpv.exe，请把它放到程序目录的 mpv 子目录下")
	}
	h := *host
	a.mu.Lock()
	main := a.mainHWND
	a.mu.Unlock()
	if h == 0 {
		if main == 0 {
			main = findAppWindow()
		}
		if main != 0 {
			h = createMpvHost(main, 0, 0, 1, 1)
			if h != 0 {
				a.mu.Lock()
				a.hostHWND = h
				a.mu.Unlock()
				showMpvHost(h, false)
			}
		}
	}
	if h == 0 {
		return fmt.Errorf("播放区域尚未就绪，请稍后重试")
	}
	a.mu.Lock()
	old := a.player
	a.player = nil
	a.mu.Unlock()
	if old != nil {
		old.Close()
	}
	p := newPlayer(
		func(name string, v interface{}) { a.onPlayerEvent(name, v) },
		func() { a.emitEvent("player:exited", nil) },
	)
	if err := p.Start(mpv, path, h); err != nil {
		logf("SwitchVideo: 重启 mpv 失败: %v", err)
		return err
	}
	a.mu.Lock()
	a.player = p
	a.mu.Unlock()
	*host = h
	return nil
}

// StopVideo 结束播放器，确保不残留 mpv 进程。
func (a *App) StopVideo() {
	a.mu.Lock()
	p := a.player
	host := a.hostHWND
	a.player = nil
	a.lastPos, a.lastDur = 0, 0
	a.mu.Unlock()

	if p != nil {
		p.Close()
	}
	if host != 0 {
		showMpvHost(host, false)
	}
}

// ---------- 房间 ----------

// startSync 建立同步连接。action 是进房意图（Issue #17）：
//   - "create"：用 room 作为自定义房间名创建房间，room 为空则服务器随机生成；
//   - "join"：加入名为 room 的已有房间；
//   - ""：旧语义（不存在则新建），仅保留给兼容路径。
func (a *App) startSync(server, room, name, password, action string) error {
	a.stopSync()

	sc := newSyncClient(func(ev SyncEvent) { a.onSyncEvent(ev) }, func() (float64, bool) {
		a.mu.Lock()
		p := a.player
		a.mu.Unlock()
		if p == nil {
			return 0, false
		}
		return p.Position()
	})

	a.mu.Lock()
	a.sync = sc
	a.roomCode = room // 自定义房间名先填上；hello 回来会换成服务器确认的最终值
	a.joinAction = normalizeJoinAction(action)
	a.connState = "connecting"
	a.selfName = name
	// 新连接：清空上一个房间的校验状态，等 hello 回来重新填充。
	a.resetVerifyStateLocked()
	a.mu.Unlock()

	logf("连接: server=%s room=%q name=%s action=%q loopback=%v", server, room, name, action, isLoopbackAddr(server))
	if isLoopbackAddr(server) {
		logf("警告: %s 是回环地址，只有本机能连；如果朋友不在同一台电脑，双方会各自连到不同的服务器", server)
	}
	a.emitEvent("room:connecting", map[string]interface{}{"room": room, "action": action})
	if err := sc.Connect(server, room, name, password, action); err != nil {
		a.mu.Lock()
		a.connState = "disconnected"
		a.mu.Unlock()
		return err
	}
	return nil
}

func (a *App) stopSync() {
	a.mu.Lock()
	sc := a.sync
	a.sync = nil
	a.roomState = ""
	a.roomCode = ""
	a.joinAction = ""
	a.connState = "idle"
	// 离房/换房要清掉语音凭据：Token 属于"上一个房间"，留着只会让前端连错房间。
	a.voiceURL, a.voiceToken = "", ""
	// Issue #18：房间级校验信息也属于上一个房间，一起清掉。
	a.resetVerifyStateLocked()
	a.mu.Unlock()
	if sc != nil {
		sc.Close()
	}
}

// CreateRoom 用当前已载入的视频创建房间（Issue #17：支持自定义房间名）。
// customRoom 留空表示由服务器随机生成 6 位房间码；填了则按「中文/英文/数字、最多 6 字」
// 校验，规范化后通过 action=create 发给服务器，已存在时由服务器返回 joinError。
func (a *App) CreateRoom(customRoom, name, password string) (map[string]interface{}, error) {
	a.mu.Lock()
	hasVideo := a.player != nil
	server := a.cfg.Server
	a.mu.Unlock()

	if !hasVideo {
		return nil, fmt.Errorf("请先选择一部本地视频")
	}
	if strings.TrimSpace(server) == "" {
		return nil, fmt.Errorf("还没有配置服务器地址，请打开设置填写")
	}
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("请填写昵称")
	}
	code := ""
	if strings.TrimSpace(customRoom) != "" {
		code = normalizeRoomCode(customRoom)
		if err := validateRoomCode(code); err != nil {
			return nil, err
		}
	}
	if err := a.startSync(server, code, name, password, ActionCreate); err != nil {
		return nil, err
	}
	return map[string]interface{}{"ok": true, "room": code}, nil
}

// JoinRoom 加入已有房间（Issue #17：action=join，房间不存在由服务器返回 joinError）。
func (a *App) JoinRoom(room, name, password string) (map[string]interface{}, error) {
	a.mu.Lock()
	hasVideo := a.player != nil
	server := a.cfg.Server
	a.mu.Unlock()

	code := normalizeRoomCode(room)
	if code == "" {
		return nil, fmt.Errorf("请填写房间名")
	}
	if err := validateRoomCode(code); err != nil {
		return nil, err
	}
	if !hasVideo {
		return nil, fmt.Errorf("请先选择一部本地视频")
	}
	if strings.TrimSpace(server) == "" {
		return nil, fmt.Errorf("还没有配置服务器地址，请打开设置填写")
	}
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("请填写昵称")
	}
	if err := a.startSync(server, code, name, password, ActionJoin); err != nil {
		return nil, err
	}
	return map[string]interface{}{"ok": true, "room": code}, nil
}

// currentJoinAction 返回本次进房意图（create / join / ""），受 mu 保护。
func (a *App) currentJoinAction() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.joinAction
}

// ensureRoomActionHint 在服务端没有 action 约定（旧版服务器，create 已存在时会静默加入）
// 时，为「创建却进了已有房间」这种罕见情况补一条提示；新服务器会直接返回 joinError，
// 走到这里的 created=false 只会出现在旧版服务器上。
func ensureRoomActionHint(action string, created bool) string {
	if action == ActionCreate && !created {
		return "该房间名已存在，已进入已有房间；要新建房间请换一个房间名"
	}
	return ""
}

// friendlyJoinError 把服务端 joinError 的原文翻译成界面直接可用的提示。
// 服务端文案是英文（name already taken / wrong room password / room full …），
// 而自定义房间名相关的几条已经是中文（Issue #17）；这里统一成中文提示，
// 未知错误原样保留，方便排查而不是被吞掉。
func friendlyJoinError(msg, action string) string {
	m := strings.TrimSpace(msg)
	low := strings.ToLower(m)
	switch {
	case m == "":
		return "加入房间失败，请稍后重试"
	case strings.Contains(m, "房间名最多"):
		return m // 房间名规则（服务端原文已是中文）
	case strings.Contains(m, "房间已存在") || strings.Contains(low, "already exists"):
		return "房间已存在，请换一个房间名或改为加入房间"
	case strings.Contains(m, "房间不存在") || strings.Contains(low, "not found") || strings.Contains(low, "does not exist"):
		return "房间不存在，请检查房间名是否正确"
	case strings.Contains(low, "unknown action"):
		return "服务器版本过旧，暂不支持该操作，请升级服务器"
	case m == "name required" || strings.Contains(low, "nickname") || strings.Contains(low, "name required"):
		return "请填写昵称"
	case strings.Contains(low, "name already taken"):
		return "该昵称已被房间里的成员占用，请换一个昵称"
	case strings.Contains(low, "password") || strings.Contains(low, "密码"):
		return "房间密码不正确，请检查后重试"
	case strings.Contains(low, "room full") || strings.Contains(m, "房间已满"):
		return "房间人数已满"
	case strings.Contains(m, "请输入房间名"):
		return "请填写房间名"
	}
	if action == ActionJoin && strings.Contains(m, "请输入") {
		return "请填写房间名"
	}
	return m
}

// LeaveRoom 离开房间并停止播放。
func (a *App) LeaveRoom() {
	a.stopSync()
	a.StopVideo()
	a.emitEvent("room:left", nil)
}

// CopyText 复制到剪贴板（房间码、诊断信息）。
func (a *App) CopyText(s string) {
	wailsruntime.ClipboardSetText(a.ctx, s)
}

// GetState 返回界面需要的当前状态（前端每秒拉一次作为兜底）。
func (a *App) GetState() map[string]interface{} {
	a.mu.Lock()
	p := a.player
	pos, dur := a.lastPos, a.lastDur
	paused := a.isPaused
	room := a.roomCode
	conn := a.connState
	sc := a.sync
	name := a.videoName
	size := a.videoSize
	server := a.cfg.Server
	vol := a.volume
	voiceAvailable := a.voiceURL != "" && a.voiceToken != ""
	ontop := a.cfg.alwaysOnTop()
	closeToTray := a.cfg.closeToTray()
	verifyHost := a.verifyHost
	verifyMode := a.verifyMode
	refFile := a.refFile
	refSize := a.refSize
	refDuration := a.refDuration
	refHash := a.refHash
	selfName := a.selfName
	blockReason := a.playBlockReasonLocked()
	selfMismatch := a.isSelfMismatchedLocked()
	videoEpoch := a.videoEpoch
	refSwitcher := a.refSwitcher
	a.mu.Unlock()

	if p != nil {
		if v, ok := p.Position(); ok {
			pos = v
		}
		if v, ok := p.Duration(); ok && v > 0 {
			dur = v
		}
	}
	members := []MemberInfo{}
	if sc != nil {
		if m := sc.Members(); m != nil {
			members = m
		}
	}
	return map[string]interface{}{
		"position":       pos,
		"duration":       dur,
		"paused":         paused,
		"volume":         vol,
		"room":           room,
		"conn":           conn,
		"members":        members,
		"videoName":      name,
		"videoSize":      size,
		"server":         server,
		"loopback":       isLoopbackAddr(server),
		"version":        AppVersion,
		"voiceAvailable": voiceAvailable,
		"alwaysOnTop":    ontop,
		"closeToTray":    closeToTray,
		// —— Issue #18：片源一致性 / 房主 / 校验模式 / 参考片源 ——
		"host":            verifyHost,
		"verifyMode":      verifyMode,
		"refFile":         refFile,
		"refSize":         refSize,
		"refDuration":     refDuration,
		"refHash":         refHash,
		"myName":          selfName,
		"videoEpoch":      videoEpoch,
		"refSwitcher":     refSwitcher,
		"playBlocked":     blockReason != "",
		"playBlockReason": blockReason,
		"selfMismatch":    selfMismatch,
	}
}

// SetVerifyMode 房主切换房间片源校验模式（Issue #18：strict / lenient）。
// 非房主调用会被服务器以 error{code:"HOST_ONLY"} 拒绝；本地先校验取值。
// 成功后服务器广播 members（带新的 verifyMode 与重算后的 fileMatch），本地状态以广播为准。
func (a *App) SetVerifyMode(mode string) error {
	norm, ok := normalizeVerifyMode(mode)
	if !ok || strings.TrimSpace(mode) == "" {
		return fmt.Errorf("校验模式只能是 strict 或 lenient")
	}
	a.mu.Lock()
	sc := a.sync
	host := a.verifyHost
	self := a.selfName
	a.mu.Unlock()
	if sc == nil {
		return fmt.Errorf("尚未加入房间")
	}
	if host != "" && self != "" && host != self {
		return fmt.Errorf("只有房主可以修改校验模式")
	}
	if err := sc.SendRoomConfig(norm); err != nil {
		return err
	}
	logf("请求切换校验模式: %s", norm)
	return nil
}

// VoiceConfig 返回当前房间的 LiveKit 接入信息，供前端迟挂载/重连时取当前值。
// 无语音（服务端未配置 LIVEKIT_*、或还没进房）时返回空 map —— 前端据此判定"不渲染语音 UI"。
func (a *App) VoiceConfig() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.voiceURL == "" || a.voiceToken == "" {
		return map[string]string{}
	}
	return map[string]string{"url": a.voiceURL, "token": a.voiceToken}
}

// ---------- 播放控制 ----------

func (a *App) TogglePlay() (bool, error) {
	a.mu.Lock()
	p := a.player
	paused := a.isPaused
	a.mu.Unlock()
	if p == nil {
		return paused, fmt.Errorf("播放器未就绪")
	}
	// 以 mpv 的真实状态为准：a.isPaused 只是属性事件的缓存，可能慢一拍，
	// 连续点两下时会导致"看起来没反应"。
	if v, ok := p.IsPaused(); ok {
		paused = v
	}
	if paused {
		// Issue #18 双重拦截（本地侧）：房间有参考片源且任一在线成员 fileMatch != "ok"，
		// 直接挡住起播——不发送 play，强制保持暂停，并把原因推给界面。
		if reason := a.playBlockReason(); reason != "" {
			a.blockPlay(reason, "TogglePlay")
			return true, nil
		}
		pos := a.knownPos()
		rate := 1.0
		if r, ok := p.getFloat("speed"); ok && r > 0 {
			rate = r
		}
		a.setPaused(false)
		p.Play()
		a.reportPlay(pos, rate)
		logf("[本地] 播放 @%.2fs", pos)
		return false, nil
	}
	pos := a.knownPos()
	a.setPaused(true)
	p.Pause()
	a.reportPause(pos)
	logf("[本地] 暂停 @%.2fs", pos)
	return true, nil
}

// knownPos 取一个"可以安全广播"的位置：优先问 mpv，取不到退回最后一次事件里的值，
// 都没有就返回 0（只有刚启动才会出现，此时房间状态本来就是 paused@0）。
func (a *App) knownPos() float64 {
	a.mu.Lock()
	p := a.player
	last := a.lastPos
	a.mu.Unlock()
	if p != nil {
		if v, ok := p.Position(); ok && v >= 0 {
			return v
		}
	}
	return last
}

func (a *App) Seek(pos float64) error {
	a.mu.Lock()
	p := a.player
	sc := a.sync
	dur := a.lastDur
	a.mu.Unlock()
	if p == nil {
		return fmt.Errorf("播放器未就绪")
	}
	if pos < 0 {
		pos = 0
	}
	if dur > 0 && pos > dur {
		pos = dur
	}
	if err := p.Seek(pos); err != nil {
		return err
	}
	if sc != nil {
		sc.ReportSeek(pos)
	}
	logf("[本地] 跳转到 %.2fs", pos)
	return nil
}

func (a *App) SetRate(rate float64) error {
	a.mu.Lock()
	p := a.player
	sc := a.sync
	a.mu.Unlock()
	if p == nil {
		return fmt.Errorf("播放器未就绪")
	}
	if err := p.SetRate(rate); err != nil {
		return err
	}
	if sc != nil {
		sc.SetRate(rate)
	}
	return nil
}

func (a *App) SetVolume(v float64) error {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	a.mu.Lock()
	p := a.player
	a.volume = v
	a.mu.Unlock()
	if p == nil {
		return fmt.Errorf("播放器未就绪")
	}
	return p.SetVolume(v)
}

func (a *App) ToggleFullscreen() bool {
	a.mu.Lock()
	a.full = !a.full
	full := a.full
	a.mu.Unlock()
	if full {
		wailsruntime.WindowFullscreen(a.ctx)
	} else {
		wailsruntime.WindowUnfullscreen(a.ctx)
	}
	return full
}

// ---------- 片源一致性：房间级校验状态与双拦截（Issue #18） ----------

// resetVerifyStateLocked 清空房间级校验状态（需持有 a.mu）。离房 / 换房 / 新连接时调用。
func (a *App) resetVerifyStateLocked() {
	a.verifyHost = ""
	a.verifyMode = VerifyModeStrict
	a.refFile = ""
	a.refSize = 0
	a.refDuration = 0
	a.refHash = ""
	a.roomMembers = nil
	// Issue #16：片源世代 / 最近切换者也属于上一个房间，一并清掉。
	a.videoEpoch = 0
	a.refSwitcher = ""
	a.switchToken = nil
}

// roomHasRefLocked 房间是否已建立可校验的参考片源（与服务端 refReadyForPlay 口径一致：
// 有哈希或有正时长才算；只有文件名不足以判断一致性）。
func (a *App) roomHasRefLocked() bool {
	return a.refHash != "" || a.refDuration > 0
}

// memberMatch 取成员的一致性结果：空串按 "pending" 处理（旧服务器 / 尚未上报）。
func memberMatch(m MemberInfo) string {
	if m.FileMatch == "" {
		return FileMatchPending
	}
	return m.FileMatch
}

// isHostMember 判断成员是否是当前房主：优先 isHost 标记，缺省时按昵称匹配 host。
func isHostMember(m MemberInfo, host string) bool {
	if m.IsHost {
		return true
	}
	return host != "" && m.Name == host
}

// badMembersLocked 列出所有在线成员中 fileMatch != "ok" 的人（需持有 a.mu）。
// 未带 online 字段的旧服务器成员视为在线（omitempty 时默认零值，服务端只下发在线成员）。
func (a *App) badMembersLocked() []MemberInfo {
	if !a.roomHasRefLocked() {
		return nil
	}
	var bad []MemberInfo
	for _, m := range a.roomMembers {
		if memberMatch(m) != FileMatchOK {
			bad = append(bad, m)
		}
	}
	return bad
}

// describeBadMembers 生成 "B(不一致)、C(待校验)" 形式的人名列表，与服务端 mismatchSummary 一致。
func describeBadMembers(bad []MemberInfo) string {
	parts := make([]string, 0, len(bad))
	for _, m := range bad {
		reason := "不一致"
		if memberMatch(m) == FileMatchPending {
			reason = "待校验"
		}
		parts = append(parts, m.Name+"("+reason+")")
	}
	return strings.Join(parts, "、")
}

// playBlockReasonLocked 房间级播放拦截判定（需持有 a.mu）：
// 房间有参考片源且任一在线成员 fileMatch != "ok" 时返回中文原因，否则返回空串。
// 原因里点名不一致/待校验成员与当前校验模式，方便用户知道该换片还是该切宽松模式。
func (a *App) playBlockReasonLocked() string {
	bad := a.badMembersLocked()
	if len(bad) == 0 {
		return ""
	}
	modeLabel := "严格校验"
	if a.verifyMode == VerifyModeLenient {
		modeLabel = "仅校验时长"
	}
	msg := "片源校验未通过，无法播放（当前模式：" + modeLabel + "）；以下成员片源不一致或尚未上报：" + describeBadMembers(bad)
	if a.verifyHost != "" && a.verifyHost == a.selfName {
		msg += "。请重新选择与房间一致的视频，或切换为「仅校验时长」"
	} else {
		msg += "。请重新选择与房间一致的视频，或请房主切换为「仅校验时长」"
	}
	return msg
}

// playBlockReason 返回当前是否被房间级校验拦截（空串 = 允许播放）。
func (a *App) playBlockReason() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.playBlockReasonLocked()
}

// isSelfMismatchedLocked 自己那一行的 fileMatch 不是 ok（需持有 a.mu）。
// 房间无参考时不拦截（旧房间 / 尚未有人上报片源）。
func (a *App) isSelfMismatchedLocked() bool {
	if !a.roomHasRefLocked() || a.selfName == "" {
		return false
	}
	for _, m := range a.roomMembers {
		if m.Name == a.selfName {
			return memberMatch(m) != FileMatchOK
		}
	}
	return false
}

// isSelfMismatched 同 isSelfMismatchedLocked，自行加锁（供事件回调使用）。
func (a *App) isSelfMismatched() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.isSelfMismatchedLocked()
}

// blockPlay 拦截本地起播：强制暂停、不发 play，推送 room:mismatch / room:error 警告。
// 调用方（TogglePlay / onPlayerEvent pause / applyRemote）已确认处于拦截条件。
func (a *App) blockPlay(reason, source string) {
	a.mu.Lock()
	p := a.player
	a.isPaused = true
	a.roomState = "paused"
	self := a.selfName
	members := append([]MemberInfo(nil), a.roomMembers...)
	host, mode := a.verifyHost, a.verifyMode
	a.mu.Unlock()

	if p != nil {
		p.Pause()
	}
	logf("[校验拦截] %s: %s", source, reason)
	a.emitEvent("player:paused", true)
	a.emitEvent("room:mismatch", map[string]interface{}{
		"reason":     reason,
		"source":     source,
		"host":       host,
		"verifyMode": mode,
		"myName":     self,
		"members":    members,
	})
	a.emitEvent("room:error", reason)
}

// applyRoomMetaLocked 把 hello / members 携带的房间级校验信息写入 App（需持有 a.mu）。
// verifyMode 缺省按 strict（与服务端 normalizeVerifyMode 一致）；refHash 做规范化。
// Issue #16：videoEpoch / refSwitcher 一并写入（旧服务器缺省时为 0 / ""）。
func (a *App) applyRoomMetaLocked(host, verifyMode, refFile string, refSize int64, refDuration float64, refHash string, videoEpoch int, refSwitcher string) {
	a.verifyHost = host
	if mode, ok := normalizeVerifyMode(verifyMode); ok {
		a.verifyMode = mode
	} else {
		a.verifyMode = VerifyModeStrict
	}
	a.refFile = refFile
	a.refSize = refSize
	a.refDuration = refDuration
	a.refHash = normalizeFileHash(refHash)
	a.videoEpoch = videoEpoch
	a.refSwitcher = refSwitcher
}

// ---------- 同步事件 ----------

func (a *App) onSyncEvent(ev SyncEvent) {
	switch ev.Kind {
	case "joined":
		d, _ := ev.Data.(map[string]interface{})
		room, _ := d["room"].(string)
		created, _ := d["created"].(bool)
		state, _ := d["state"].(string)
		pos, _ := d["position"].(float64)
		rate, _ := d["rate"].(float64)
		members, _ := d["members"].([]MemberInfo)
		again, _ := d["again"].(bool)
		voiceURL, _ := d["voiceUrl"].(string)
		voiceToken, _ := d["voiceToken"].(string)
		host, _ := d["host"].(string)
		verifyMode, _ := d["verifyMode"].(string)
		refFile, _ := d["refFile"].(string)
		refSize, _ := d["refSize"].(float64)
		refDuration, _ := d["refDuration"].(float64)
		refHash, _ := d["refHash"].(string)
		videoEpoch := toInt(d["videoEpoch"])
		refSwitcher, _ := d["refSwitcher"].(string)

		voiceOn := voiceURL != "" && voiceToken != ""
		// 只记 token 长度，内容绝不进日志（公开文档/issue 里贴日志不泄漏凭据）
		logf("joined room=%s created=%v again=%v state=%s pos=%.2f members=%d voice=%d tokenLen=%d host=%q verifyMode=%q ref=%q/%d/%.1f epoch=%d switcher=%q",
			room, created, again, state, pos, len(members), boolToInt(voiceOn), len(voiceToken), host, verifyMode, refFile, int64(refSize), refDuration, videoEpoch, refSwitcher)

		a.mu.Lock()
		a.roomCode = room
		a.connState = "connected"
		a.fileSent = false
		a.voiceURL, a.voiceToken = voiceURL, voiceToken
		a.roomMembers = append([]MemberInfo(nil), members...)
		a.applyRoomMetaLocked(host, verifyMode, refFile, int64(refSize), refDuration, refHash, videoEpoch, refSwitcher)
		action := a.joinAction
		name, size, dur, hash := a.videoName, a.videoSize, a.videoDur, a.videoHash
		sc := a.sync
		a.mu.Unlock()

		a.applyRemote(state, pos, rate)

		// 只有完整有效的片源信息才发送并标记完成；duration=0 时等待 mpv 事件补发。
		a.trySendFileInfo(sc, name, size, dur, hash)

		// 旧版服务器没有 action 语义时，create 撞到已有房间会静默加入 —— 补一条明确提示。
		hint := ""
		if !again {
			hint = ensureRoomActionHint(action, created)
		}
		a.emitEvent("room:joined", map[string]interface{}{
			"room": room, "created": created, "state": state,
			"position": pos, "rate": rate, "members": members, "again": again,
			"voiceUrl": voiceURL, "voiceToken": voiceToken,
			"action": action, "hint": hint,
			"host": host, "verifyMode": verifyMode,
			"refFile": refFile, "refSize": int64(refSize), "refDuration": refDuration, "refHash": refHash,
			"videoEpoch": videoEpoch, "refSwitcher": refSwitcher,
		})

	case "state":
		d, _ := ev.Data.(map[string]interface{})
		state, _ := d["state"].(string)
		pos, _ := d["position"].(float64)
		rate, _ := d["rate"].(float64)
		op, _ := d["operator"].(string)
		reason, _ := d["reason"].(string)
		file, _ := d["file"].(string)
		videoEpoch := toInt(d["videoEpoch"])
		// Issue #16 房内换片：其他成员发起了换片。这里**只是被通知**：
		//   - 把房间定位到 0 秒并暂停（不离开房间、不断开语音、不改参考片源）；
		//   - 把视频世代 / 参考文件名同步过来，自己那一行随之变成 pending；
		//   - 推送 room:videoSwitched 让前端提示"X 切换了新视频『file』，请选择对应本地视频"。
		// 之后用户选片时 shouldInitiateSwitchLocked() 为 false → 只发 fileInfo 对齐，
		// 绝不会再发 switchVideo 把别人打成 pending（docs §13.5）。
		if reason == "switchVideo" {
			a.applyRemoteVideoCut(state, pos, rate, file, videoEpoch, op)
			a.emitEvent("room:videoSwitched", map[string]interface{}{
				"operator":   op,
				"file":       file,
				"videoEpoch": videoEpoch,
			})
			a.emitEvent("room:state", map[string]interface{}{
				"state": state, "position": pos, "rate": rate, "operator": op, "reason": reason,
				"file": file, "videoEpoch": videoEpoch,
			})
			return
		}
		a.applyRemote(state, pos, rate)
		if reason == "fileMismatch" {
			// 服务端因片源不一致自动暂停 / 弹回：给界面一条明确提示。
			a.emitEvent("room:mismatch", map[string]interface{}{
				"reason":   "服务器因片源不一致自动暂停",
				"source":   "fileMismatch",
				"operator": op,
			})
		}
		a.emitEvent("room:state", map[string]interface{}{
			"state": state, "position": pos, "rate": rate, "operator": op, "reason": reason,
		})

	case "members":
		if d, ok := ev.Data.(map[string]interface{}); ok {
			members, _ := d["members"].([]MemberInfo)
			host, _ := d["host"].(string)
			verifyMode, _ := d["verifyMode"].(string)
			refFile, _ := d["refFile"].(string)
			refSize, _ := d["refSize"].(float64)
			refDuration, _ := d["refDuration"].(float64)
			refHash, _ := d["refHash"].(string)
			videoEpoch := toInt(d["videoEpoch"])
			refSwitcher, _ := d["refSwitcher"].(string)
			a.mu.Lock()
			a.roomMembers = append([]MemberInfo(nil), members...)
			a.applyRoomMetaLocked(host, verifyMode, refFile, int64(refSize), refDuration, refHash, videoEpoch, refSwitcher)
			a.mu.Unlock()
		}
		a.emitEvent("room:members", ev.Data)

	case "notice":
		a.emitEvent("room:notice", ev.Data)

	case "reconnecting":
		a.mu.Lock()
		a.connState = "reconnecting"
		a.mu.Unlock()
		a.emitEvent("room:reconnecting", ev.Data)

	case "joinError":
		// Issue #17：服务端显式拒绝进房（房间已存在 / 不存在 / 名称非法 / 密码错误…）。
		// 把服务端原文翻译成友好提示后发给前端，前端按 room:error 展示（表单页直接显示，
		// 尚未切到播放页）。这里只透传，不再动 joinAttempt 等前端状态。
		msg, _ := ev.Data.(string)
		friendly := friendlyJoinError(msg, a.currentJoinAction())
		logf("进房失败: server=%q uimsg=%q", msg, friendly)
		a.mu.Lock()
		a.connState = "disconnected"
		a.mu.Unlock()
		a.emitEvent("room:error", friendly)

	case "error":
		// Issue #18：error 现在带机器可读 code（FILE_MISMATCH / HOST_ONLY / INVALID_VERIFY_MODE）。
		// 普通 error（如限流、bad json）仍然视为连接层错误；片源类错误不把连接标成断开。
		msg, code := "", ""
		switch v := ev.Data.(type) {
		case map[string]interface{}:
			msg, _ = v["message"].(string)
			code, _ = v["code"].(string)
		case string:
			msg = v
		}
		if msg == "" {
			msg = "服务器返回错误"
		}
		logf("recv error code=%q msg=%q", code, msg)
		if code == CodeFileMismatch {
			a.forcePausedForMismatch()
			a.emitEvent("room:mismatch", map[string]interface{}{
				"reason": msg,
				"source": "server:" + code,
				"code":   code,
			})
			a.emitEvent("room:error", msg)
			return
		}
		if code != "" {
			// HOST_ONLY / INVALID_VERIFY_MODE 等：只提示，不断开连接。
			a.emitEvent("room:error", msg)
			return
		}
		a.mu.Lock()
		a.connState = "disconnected"
		a.mu.Unlock()
		a.emitEvent("room:error", msg)

	case "closed":
		// 只是"这条连接断了"，重连由同步层自己接手，界面先显示重连中
		a.mu.Lock()
		a.connState = "reconnecting"
		a.mu.Unlock()
		a.emitEvent("room:closed", ev.Data)
	}
}

// applyRemote 把服务器状态落到本地播放器。
// 状态切换时严格（0.5s），纯位置同步时宽松（1.5s），避免播放中频繁打断。
func (a *App) applyRemote(state string, pos, rate float64) {
	if !validRemoteRate(rate) {
		rate = 1.0
	}
	a.mu.Lock()
	p := a.player
	prev := a.roomState
	a.isPaused = state != "playing"
	sc := a.sync
	// Issue #18 双重拦截（跟随远端侧）：远端 sync "playing" 到来时，如果房间有参考片源且
	// 自己这一行 fileMatch != "ok"（或任一在线成员不一致，播放当前就不该发生），
	// 拒绝跟随播放——保持暂停并给出警告，不向房间回报 playing。
	blocked := state == "playing" && a.isSelfMismatchedLocked()
	if blocked {
		a.roomState = "paused"
	} else {
		a.roomState = state
	}
	a.mu.Unlock()

	if p == nil {
		if blocked {
			a.notifyRemoteBlocked()
		}
		return
	}
	threshold := 1.5
	if prev != state {
		threshold = 0.5
	}
	if cur, ok := p.Position(); !ok || math.Abs(cur-pos) > threshold {
		logf("applyRemote seek %.2f -> %.2f (cur=%.2f thr=%.1f state=%s)", cur, pos, cur, threshold, state)
		p.Seek(pos)
	}
	// 倍速与位置、暂停状态同属一份权威同步状态；暂停时设置可让下次播放沿用。
	if err := p.SetRate(rate); err != nil {
		logf("applyRemote 设置倍速 %.2f 失败: %v", rate, err)
	}
	if blocked {
		logf("applyRemote: 远端要求播放，但本地片源未通过校验，保持暂停")
		p.Pause()
		a.notifyRemoteBlocked()
		return
	}
	if state == "playing" {
		p.Play()
	} else {
		p.Pause()
	}
	// 跟上远端后立刻回报自己的成员状态，别让成员面板等到下一次心跳
	if sc != nil {
		sc.ReportMemberState(state)
	}
}

// applyRemoteVideoCut 处理远端 switchVideo 通知（Issue #16）：房间被重置为 paused @ 0，
// 本地播放器也必须定格在 0 秒（即使 mpv 已经在 0 也要显式 pause + seek 0，避免"旧片继续播"）。
// 同时把房间的 videoEpoch / refFile 写进本地状态，让自己变成待校验（pending）并等待用户选片。
// 绝不调用 stopSync / LeaveRoom，语音（LiveKit）与 WebSocket 房间连接完全不动。
func (a *App) applyRemoteVideoCut(state string, pos, rate float64, file string, videoEpoch int, operator string) {
	if !validRemoteRate(rate) {
		rate = 1.0
	}
	a.mu.Lock()
	p := a.player
	a.isPaused = true
	a.roomState = "paused"
	a.lastPos = 0
	a.fileSent = false
	a.fileInfoPending = false
	if videoEpoch > 0 {
		a.videoEpoch = videoEpoch
	}
	if file != "" {
		a.refFile = file
	}
	a.mu.Unlock()

	if p != nil {
		_ = p.Pause()
		_ = p.Seek(0)
		_ = p.SetRate(rate)
	}
	logf("[换片] 远端 %q 切换了新视频 file=%q epoch=%d：本地暂停并回到 0 秒，等待重新选片", operator, file, videoEpoch)
	a.emitEvent("player:paused", true)
}

// toInt 把事件 map 里的数字（float64 或 int）安全转成 int，取不到返回 0。
func toInt(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// shouldInitiateSwitchLocked 实现 Issue #16 的客户端决策规则（docs §13.5，需持有 a.mu）：
//
//   - 自己当前**不是** "ok"（pending / mismatch）且房间已有参考片源且 refSwitcher 不是自己
//     → false：只发 fileInfo 对齐房间已有参考，绝不再发 switchVideo（否则 videoEpoch 再次
//       递增，把别人打成 pending）；
//   - 其它情况（自己是 ok，或自己就是 refSwitcher，或房间还没有参考片源）
//     → true：发 switchVideo，把自己的新片设为房间参考、重置房间 paused@0。
//
// 未进房（没有 sync 客户端）时返回 true：此时只更新本地播放器，不涉及房间语义。
func (a *App) shouldInitiateSwitchLocked() bool {
	if a.sync == nil {
		return true
	}
	if !a.roomHasRefLocked() {
		return true
	}
	if a.selfName != "" && a.refSwitcher == a.selfName {
		return true
	}
	// 自己那一行：找不到时按 pending 处理（memberMatch 口径），即"对齐已有参考"。
	selfMatch := FileMatchPending
	if a.selfName != "" {
		for _, m := range a.roomMembers {
			if m.Name == a.selfName {
				selfMatch = memberMatch(m)
				break
			}
		}
	}
	if selfMatch != FileMatchOK {
		return false
	}
	return true
}

// notifyRemoteBlocked 远端请求播放被本地片源校验拦下时的界面提示/事件（不碰播放器）。
func (a *App) notifyRemoteBlocked() {
	a.mu.Lock()
	reason := a.playBlockReasonLocked()
	a.isPaused = true
	a.mu.Unlock()
	if reason == "" {
		reason = "片源校验未通过，无法播放"
	}
	a.emitEvent("player:paused", true)
	a.emitEvent("room:mismatch", map[string]interface{}{
		"reason": reason,
		"source": "remoteSync",
	})
	a.emitEvent("room:error", reason)
}

// forcePausedForMismatch 服务端判定片源不一致（error{code:"FILE_MISMATCH"} 或
// sync{state:"paused",reason:"fileMismatch"}）时强制本地保持暂停。
func (a *App) forcePausedForMismatch() {
	a.mu.Lock()
	p := a.player
	a.isPaused = true
	a.roomState = "paused"
	a.mu.Unlock()
	if p != nil {
		p.Pause()
	}
	a.emitEvent("player:paused", true)
}

func validRemoteRate(rate float64) bool {
	return rate > 0 && rate < 8 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

// trySendFileInfo 只有 WebSocket 实际写入成功后才设置 fileSent。
// 无效时长或发送失败都会保留 false，使后续 duration/重连路径仍能补发。
// Issue #18：fileInfo 携带 Quick Hash（LoadVideo 时算好），strict 模式下服务端据此判定一致性。
func (a *App) trySendFileInfo(sc *SyncClient, name string, size int64, dur float64, fileHash string) {
	if sc == nil || !sc.SetFileInfo(name, size, dur, fileHash) {
		return
	}
	a.mu.Lock()
	if a.sync == sc {
		a.fileSent = true
		a.fileInfoPending = false // 已带有效时长发出，无需再补报
	}
	a.mu.Unlock()
}

// onPlayerEvent 处理 mpv 属性变化；本地操作在这里上报，回声在这里被过滤。
func (a *App) onPlayerEvent(name string, v interface{}) {
	switch name {
	case "time-pos":
		if f, ok := v.(float64); ok && f >= 0 {
			a.mu.Lock()
			a.lastPos = f
			a.mu.Unlock()
		}
	case "duration":
		if f, ok := v.(float64); ok && f > 0 {
			a.mu.Lock()
			a.lastDur = f
			a.videoDur = f
			sc := a.sync
			sent := a.fileSent
			pending := a.fileInfoPending
			tok := a.switchToken
			epoch := a.videoEpoch
			vname, vsize, vhash := a.videoName, a.videoSize, a.videoHash
			a.mu.Unlock()
			// Issue #16：换片时 switchVideo 可能只带 duration=0 发出去（fileInfoPending=true），
			// 新片时长读出来后必须再补一次 fileInfo（服务端据此更新 refDuration / 校验时长）。
			// 只认本次换片身份的 duration（避免换片瞬间旧片残留事件被误报）：
			//   - 路径不同 / 世代已变 / 已换新 mpv 进程 → 不是新片的时长，只更新 lastDur/videoDur；
			//   - 身份匹配 → 按原逻辑补报（!sent || pending）。
			stale := false
			if tok != nil {
				if tok.path != "" && tok.freshMP {
					tok.freshMP = false // 新 mpv 进程的第一次 duration 就是新片的，认它
				} else if tok.epoch != epoch {
					stale = true
				}
			}
			if sc != nil && !stale && (!sent || pending) {
				a.trySendFileInfo(sc, vname, vsize, f, vhash)
			}
		}
	case "volume":
		if f, ok := v.(float64); ok {
			a.mu.Lock()
			a.volume = f
			a.mu.Unlock()
		}
	case "pause":
		b, ok := v.(bool)
		if !ok {
			return
		}
		a.mu.Lock()
		p := a.player
		st := a.roomState
		sc := a.sync
		a.mu.Unlock()

		// Issue #18 双重拦截（本地直按 / 外部解除暂停）：mpv 被直接取消暂停（b=false）时，
		// 若房间有参考片源且任一成员 fileMatch != "ok"，立刻强制暂停回去，绝不 broadcast play。
		if !b {
			if reason := a.playBlockReason(); reason != "" {
				a.blockPlay(reason, "playerUnpause")
				return
			}
		}

		a.setPaused(b)
		if sc == nil || st == "" {
			return
		}
		// 与房间状态一致 → 是我们自己下发指令造成的回声，不上报
		if b && st == "paused" {
			return
		}
		if !b && st == "playing" {
			return
		}
		pos := a.lastPos
		if p != nil {
			if v, ok := p.Position(); ok {
				pos = v
			}
		}
		if b {
			a.reportPause(pos)
		} else {
			a.reportPlay(pos, 1.0)
		}
	}
}

func (a *App) reportPlay(pos, rate float64) {
	a.mu.Lock()
	sc := a.sync
	a.mu.Unlock()
	if sc != nil {
		sc.ReportPlay(pos, rate)
	}
}

func (a *App) reportPause(pos float64) {
	a.mu.Lock()
	sc := a.sync
	a.mu.Unlock()
	if sc != nil {
		sc.ReportPause(pos)
	}
}

func (a *App) setPaused(v bool) {
	a.mu.Lock()
	a.isPaused = v
	a.mu.Unlock()
	a.emitEvent("player:paused", v)
}

// ---------- 日志 ----------

func (a *App) GetLogs() string {
	data, err := os.ReadFile(filepath.Join(os.TempDir(), "syncwatch-gui.log"))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 300 {
		lines = lines[len(lines)-300:]
	}
	return strings.Join(lines, "\n")
}

func (a *App) ClearLogs() {
	os.Remove(filepath.Join(os.TempDir(), "syncwatch-gui.log"))
}

// findMpv 按优先级找 mpv.exe：环境变量 → 程序目录 → 开发期上级目录 → PATH。
func findMpv() string {
	if p := os.Getenv("SYNCWATCH_MPV"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "mpv", "mpv.exe"),
			filepath.Join(dir, "mpv.exe"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "mpv", "mpv.exe"),
			filepath.Join(wd, "..", "windows", "mpv", "mpv.exe"),
		)
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath("mpv.exe"); err == nil {
		return p
	}
	return ""
}
