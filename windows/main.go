// syncwatch-win: 「一起看」Windows 客户端 v0.1
// 控制台程序：连接同步服务器，接管 mpv（JSON IPC 命名管道），实现多人同步播放。
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Microsoft/go-winio"
	"github.com/gorilla/websocket"
)

const (
	SOFT_DRIFT      = 0.3
	PIPE_NAME       = `\\.\pipe\syncwatch-mpv`
	HEARTBEAT_EVERY = 5 * time.Second
)

// ---------- 消息（与服务端协议一致） ----------

type Msg struct {
	Type string `json:"type"`
	Room string `json:"room,omitempty"`
	// Action 仅用于 join（Issue #17）：
	//   "create" 创建房间（房间已存在则 joinError；room 为空则服务器随机生成 6 位码）
	//   "join"   加入已存在的房间（不存在则 joinError，绝不自动新建）
	//   ""       旧客户端 / 自动重连：不存在则新建，存在则加入
	Action   string  `json:"action,omitempty"`
	Password string  `json:"password,omitempty"`
	Name     string  `json:"name,omitempty"`
	Position float64 `json:"position,omitempty"`
	Rate     float64 `json:"rate,omitempty"`
	State    string  `json:"state,omitempty"`
	Operator string  `json:"operator,omitempty"`
	AnchorMs int64   `json:"anchorMs,omitempty"`
	Error    string  `json:"error,omitempty"`
	File     string  `json:"file,omitempty"`
	Size     int64   `json:"size,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	// 以下为 Issue #18 片源一致性字段（与服务端 Msg 完全对齐）。
	// FileHash 片源 Quick Hash（64 位小写十六进制）。
	FileHash string `json:"fileHash,omitempty"`
	// VerifyMode 片源校验模式："strict"（默认）或 "lenient"，仅 join/roomConfig 使用。
	VerifyMode string `json:"verifyMode,omitempty"`
	// Host 当前房主昵称；随 hello / members 下发。
	Host string `json:"host,omitempty"`
	// 房间参考片源（房主首次上报的片源），随 hello / members 下发。
	RefFile     string  `json:"refFile,omitempty"`
	RefSize     int64   `json:"refSize,omitempty"`
	RefDuration float64 `json:"refDuration,omitempty"`
	RefHash     string  `json:"refHash,omitempty"`
	// 以下为 Issue #16 房内换片字段（与服务端 Msg 完全对齐）。
	// VideoEpoch 房间片源世代：每次 switchVideo 递增，随 hello / members / sync 下发。
	VideoEpoch int `json:"videoEpoch,omitempty"`
	// RefSwitcher 最近一次设置/切换房间参考片源的成员昵称，随 hello / members 下发。
	RefSwitcher string `json:"refSwitcher,omitempty"`
	// Code 机器可读错误码（"FILE_MISMATCH"、"HOST_ONLY" 等）。
	Code string `json:"code,omitempty"`
	// Reason 仅 sync 携带："fileMismatch" 表示片源不一致触发的自动暂停/拦截回弹；
	// "switchVideo" 表示房内换片（state:"paused", position:0, file:新参考文件名, videoEpoch:新世代）。
	Reason  string       `json:"reason,omitempty"`
	Members []MemberInfo `json:"members,omitempty"`
	// Created 仅 hello 携带：true=本次新建了房间，false=加入了已存在的房间
	Created bool `json:"created,omitempty"`
}

// invalidRoomCodeMsg 与 server/main.go 的文案保持一致，方便用户对照服务端提示。
const invalidRoomCodeMsg = "房间名最多 6 个字符，仅支持中文、英文字母和数字"

// normalizeRoomCode 去掉首尾空白，并把 ASCII a-z 转成 A-Z（与服务端规则一致）。
// 汉字与数字保持不变；其它字符原样保留，交给 validateRoomCode 拒绝。
func normalizeRoomCode(raw string) string {
	s := strings.TrimSpace(raw)
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		out = append(out, r)
	}
	return string(out)
}

// validateRoomCode 校验已经 normalizeRoomCode 过的房间名（与服务端规则一致）：
// 1~6 个 Unicode 字符（中文按 rune 计），只能包含汉字、A-Z 和 0-9。
func validateRoomCode(code string) error {
	n := utf8.RuneCountInString(code)
	if n < 1 || n > 6 {
		return errors.New(invalidRoomCodeMsg)
	}
	for _, r := range code {
		if !(unicode.Is(unicode.Han, r) || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return errors.New(invalidRoomCodeMsg)
		}
	}
	return nil
}

// RoomAction 是本端进房意图："create" 创建新房间，"join" 加入已有房间。
// 自动重连时发空字符串，沿用服务端"不存在则新建"的兼容语义。
type RoomAction string

const (
	ActionCreate RoomAction = "create"
	ActionJoin   RoomAction = "join"
	// ActionAuto：自动重连 / 旧版 -action 为空，保持 getOrCreateRoom 语义。
	ActionAuto RoomAction = ""
)

type MemberInfo struct {
	Name     string  `json:"name"`
	State    string  `json:"state"`
	File     string  `json:"file,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Size     int64   `json:"size,omitempty"`
	FileHash string  `json:"fileHash,omitempty"`
	// FileMatch 片源一致性："ok" / "mismatch" / "pending"（Issue #18）。
	FileMatch string `json:"fileMatch,omitempty"`
	// VideoEpoch 该成员最近一次对齐（fileInfo / switchVideo）的房间片源世代（Issue #16）。
	VideoEpoch int  `json:"videoEpoch,omitempty"`
	IsHost     bool `json:"isHost,omitempty"`
	Online     bool `json:"online"`
}

// 片源校验模式与错误码常量（与 server/main.go 保持一致）。
const (
	VerifyModeStrict  = "strict"
	VerifyModeLenient = "lenient"
	CodeFileMismatch  = "FILE_MISMATCH"
	CodeHostOnly      = "HOST_ONLY"
)

// ---------- mpv IPC ----------

type MpvClient struct {
	conn    net.Conn
	mu      sync.Mutex // 写锁
	nextID  int
	pending map[int]chan json.RawMessage
	pendMu  sync.Mutex
	events  chan mpvEvent // 事件处理与响应读取解耦，避免在 readLoop 内查询 mpv 时自等待
}

type mpvEvent struct {
	Event        string          `json:"event"`
	ID           int             `json:"id"`
	Name         string          `json:"name"`
	Data         json.RawMessage `json:"data"`
	RequestID    int             `json:"request_id"`
	Error        string          `json:"error"`
	PlaybackTime float64         `json:"playback-time"`
}

func dialMpv(pipe string) (*MpvClient, error) {
	timeout := 10 * time.Second
	conn, err := winio.DialPipe(pipe, &timeout)
	if err != nil {
		return nil, err
	}
	c := &MpvClient{conn: conn, pending: map[int]chan json.RawMessage{}, events: make(chan mpvEvent, 64)}
	go c.eventLoop()
	go c.readLoop()
	return c, nil
}

func (c *MpvClient) readLoop() {
	sc := bufio.NewScanner(c.conn)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var ev mpvEvent
		// mpv 对 get_property 的响应顶层是 "error":"success"（字符串），
		// 而 mpvEvent.Error 是 string，所以这里能正常解出 RequestID。
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev.Event == "property-change" || ev.Event == "seek" {
			// 事件处理可能调用 get/getBool 查询 mpv；必须让 readLoop 继续读取，
			// 否则查询响应只能等待当前处理返回，形成两秒超时并丢掉首次播放事件。
			c.events <- ev
			continue
		}
		if ev.Event == "end-file" {
			log.Println(dim("[mpv]") + " 播放结束")
			continue
		}
		if ev.RequestID != 0 {
			c.pendMu.Lock()
			ch, ok := c.pending[ev.RequestID]
			if ok {
				delete(c.pending, ev.RequestID)
			}
			c.pendMu.Unlock()
			if ok {
				ch <- ev.Data
			}
		}
	}
	log.Println(dim("[mpv]") + " IPC 断开")
}

// eventLoop 串行处理 mpv 事件，保持事件顺序；readLoop 同时继续分发查询响应。
func (c *MpvClient) eventLoop() {
	for ev := range c.events {
		switch ev.Event {
		case "property-change":
			handlePropertyChange(ev.ID, ev.Name, ev.Data)
		case "seek":
			handleMpvSeekEvent(ev.PlaybackTime)
		}
	}
}

func (c *MpvClient) cmd(args ...interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, _ := json.Marshal(map[string]interface{}{"command": args})
	_, err := c.conn.Write(append(data, '\n'))
	return err
}

// cmdAsync 发送带 reply_userdata 的命令但不等待 mpv 返回。
// 用于 Issue #16 的 loadfile：mpv 播放新文件后会立刻触发文件探测（下一帧起才回复），
// 若用同步请求/应答等待，后面的 set_property pause 会被卡住且可能超过 get_property 超时。
// 这里不等 reply_userdata，mpv 完成 loadfile 后回执会被 readLoop 当作 pending 缺失而忽略。
func (c *MpvClient) cmdAsync(replyUserdata int, args ...interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, _ := json.Marshal(map[string]interface{}{"command": args, "reply_userdata": replyUserdata})
	_, err := c.conn.Write(append(data, '\n'))
	return err
}

func (c *MpvClient) get(prop string) (json.RawMessage, error) {
	c.pendMu.Lock()
	id := c.nextID + 1000
	c.nextID++
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	c.pendMu.Unlock()

	c.mu.Lock()
	data, _ := json.Marshal(map[string]interface{}{"command": []interface{}{"get_property", prop}, "request_id": id})
	_, err := c.conn.Write(append(data, '\n'))
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case v := <-ch:
		return v, nil
	case <-time.After(2 * time.Second):
		return nil, fmt.Errorf("mpv get_property timeout: %s", prop)
	}
}

func (c *MpvClient) getFloat(prop string) float64 {
	v, _ := c.getFloatOK(prop)
	return v
}

// getFloatOK 与 getFloat 的区别：取不到值时明确返回 false。
//
// 这是 v0.3 修的关键 bug —— 原来 mpv 返回 {"data":null} 或 get_property 超时，
// json.Unmarshal 都会得到 0 且不报错，于是"当前位置"被当成 0 广播出去，
// 对端发现偏差几十秒，直接 seekTo(0)，表现为"时不时跳回片头"。
func (c *MpvClient) getFloatOK(prop string) (float64, bool) {
	raw, err := c.get(prop)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	return f, true
}

// getBool 读布尔属性。
//
// 必须单独实现：mpv 的 pause / paused-for-cache 是 JSON 布尔，
// 用 getFloat 去解会 Unmarshal 失败并静默得到 0（= false），
// 于是"是否暂停"永远读成"没暂停" —— 表现为远端发起播放时本端怎么也不动。
func (c *MpvClient) getBool(prop string) (bool, bool) {
	raw, err := c.get(prop)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

// isPaused 当前是否暂停。读不到时保守地认为"已暂停"，
// 这样 applyRemoteState 在执行播放时会无条件取消暂停，不会卡住。
func (c *MpvClient) isPaused() bool {
	b, ok := c.getBool("pause")
	if !ok {
		return true
	}
	return b
}

func (c *MpvClient) getString(prop string) string {
	raw, err := c.get(prop)
	if err != nil {
		return ""
	}
	var s string
	json.Unmarshal(raw, &s)
	return s
}

// ---------- 全局状态 ----------

var (
	mpv      *MpvClient
	ws       *websocket.Conn
	wsMu     sync.Mutex
	myName   string
	roomCode string
	// roomAction 是进房时发送的 action；自动重连改回 ActionAuto。
	roomAction RoomAction
	// requestedRoom 是用户启动时填的房间名（空 = 想新建房间），用于房间横幅提示。
	requestedRoom string
	// joined 表示已经成功收到过服务器 hello（重连时据此判断是"重连"还是"首次进房"）。
	joined   atomic.Bool
	filePath string
	// fileStateMu 保护 filePath 与"本地文件哈希/大小 + fileInfo 去重快照"的原子更新
	// （房内换片后后台补报 fileInfo 会读取当前 filePath/hash）。
	fileStateMu sync.Mutex

	// 收到 hello 前忽略本地事件（避免 mpv 初始 --pause 触发误广播）
	helloOnce sync.Once
	helloRecv atomic.Bool

	// 服务器最近一次告知的房间状态（playing/paused）。
	// 本地播放器事件若与之一致，说明是"应用远端状态"引起的回声或 mpv 启动时的
	// 延迟事件，不应再上报——否则加入一个正在播放的房间会把全房间拉回 0 秒。
	roomState atomic.Value

	// 本地是否处于"用户暂停"状态，用于 memberState
	lastCachePause bool

	// 最近一次可信的播放位置。取不到当前值时就报它，绝不报 0。
	lastGoodPos atomic.Value // float64

	// 最近一次由 mpv 查询或 speed 属性事件确认的有效倍速。
	// 播放事件与 speed 查询竞争时，不能再把查询失败伪报为 1.0。
	lastGoodRate atomic.Value // float64

	// 我们自己下发的 seek 的抑制窗口。mpv 一次 seek 会连发多个 seek 事件
	// （实测还会带一个 playback-time=0 的中间态），所以只能用"整段忽略"，
	// 单个标记匹配堵不住——放过去就是把全房间拉回片头。
	progSeekUntil atomic.Int64 // unix 毫秒

	// 上次上报过的跳转位置，用来过滤同一位置重复上报（mpv 常连发多条）
	lastReportedSeek atomic.Value // float64

	// 防止 mpv 连发 seek 事件时并发跑多份上报流程
	seekReporting atomic.Bool

	// 上次上报过的成员状态，没变化就不重复发（否则每 5 秒刷一次屏）
	lastMemberState atomic.Value // string

	// ---------- Issue #18：片源一致性状态 ----------
	// 本地片源 Quick Hash 与大小（启动时计算一次；失败时为空串，视为未上报）。
	localFileSize atomic.Int64
	localFileHash atomic.Value // string

	// 最近一次已发送的 fileInfo 内容，内容未变不重复上报。
	fileInfoMu      sync.Mutex
	lastFileInfo    fileInfoSnapshot
	hasLastFileInfo bool
	// fileInfoGen 去重快照的"世代"：换片（resetFileInfoCache）时递增，
	// 让进房时排队的 500ms 延迟 sendFileInfo 自动作废。
	fileInfoGen uint64

	// 房间级校验状态（由 hello / members 更新，由 verifyMu 保护）。
	verifyMu sync.RWMutex
	// roomHost 当前房主昵称。
	roomHost string
	// verifyMode 当前校验模式："strict"（默认）/ "lenient"。
	verifyMode string
	// refFile / refHash / refDuration / refSize 房间参考片源（是否已建立参考）。
	refFile     string
	refHash     string
	refDuration float64
	refSize     int64
	// myFileMatch 自己在该房间中的 fileMatch："ok" / "mismatch" / "pending"（未上报时默认 pending）。
	myFileMatch string
	// mismatchedNames 在线成员中 fileMatch != "ok" 的昵称列表。
	mismatchedNames []string
	// ---------- Issue #16：房内换片状态 ----------
	// videoEpoch 房间当前片源世代（随 hello / members / sync 更新）。
	videoEpoch int
	// refSwitcher 最近一次设置/切换房间参考片源的成员昵称。
	refSwitcher string
	// switchPromptedEpoch 上一次打印"换片后请重新选片"提示时的片源世代（同一世代防抖，
	// 避免 sync(switchVideo) 与随后的 members 各打一遍醒目提示；0 表示尚未提示）。
	switchPromptedEpoch int
)

// fileInfoSnapshot 记录上次发送的 fileInfo 内容，用于避免重复发送。
type fileInfoSnapshot struct {
	File     string
	Size     int64
	Duration float64
	FileHash string
}

// verifyStateSnapshot 是一份校验状态快照（读锁内拷贝，供判断/展示使用）。
type verifyStateSnapshot struct {
	RoomHost        string
	VerifyMode      string
	RefFile         string
	RefHash         string
	RefDuration     float64
	RefSize         int64
	MyFileMatch     string
	MismatchedNames []string
	VideoEpoch      int
	RefSwitcher     string
}

// hasRef 房间是否已建立参考片源：参考有哈希或有时长（与服务端 refReadyForPlay 口径一致）。
// 客户端在 play 拦截判定时也要求参考"可用于校验"：refHash != "" || refDuration > 0。
func (s verifyStateSnapshot) hasRef() bool {
	return s.RefHash != "" || s.RefDuration > 0
}

// roomHasMismatch 房间已建立参考，且存在 fileMatch != "ok" 的在线成员 → 应拦截本地播放。
func (s verifyStateSnapshot) blocksPlay() bool {
	return s.hasRef() && len(s.MismatchedNames) > 0
}

// verifyModeLabel 校验模式的中文名（与服务端 verifyModeLabel 文案一致）。
func verifyModeLabel(mode string) string {
	if strings.EqualFold(mode, VerifyModeLenient) {
		return "仅校验时长"
	}
	return "严格校验"
}

// normalizeVerifyMode 规范化校验模式：空 → "strict"；"strict"/"lenient" 原样；其它非法返回空串。
func normalizeVerifyMode(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return VerifyModeStrict
	}
	if s == VerifyModeStrict || s == VerifyModeLenient {
		return s
	}
	return ""
}

// fileMatchLabel 给成员列表展示的片源一致性标签。
func fileMatchLabel(match string) string {
	switch match {
	case "ok":
		return "一致"
	case "mismatch":
		return "不一致"
	default:
		return "待校验"
	}
}

// getVerifyState 读取当前校验状态快照。
func getVerifyState() verifyStateSnapshot {
	verifyMu.RLock()
	defer verifyMu.RUnlock()
	s := verifyStateSnapshot{
		RoomHost:    roomHost,
		VerifyMode:  verifyMode,
		RefFile:     refFile,
		RefHash:     refHash,
		RefDuration: refDuration,
		RefSize:     refSize,
		MyFileMatch: myFileMatch,
		VideoEpoch:  videoEpoch,
		RefSwitcher: refSwitcher,
	}
	if len(mismatchedNames) > 0 {
		s.MismatchedNames = append([]string(nil), mismatchedNames...)
	}
	return s
}

// isRoomHost 自己当前是否是房主。
func isRoomHost() bool {
	return getVerifyState().RoomHost == myName && myName != ""
}

// onlineMismatched 根据成员列表计算 fileMatch != "ok" 的在线成员昵称（保持列表顺序）。
func onlineMismatched(ms []MemberInfo) []string {
	var bad []string
	for _, m := range ms {
		if !m.Online {
			continue
		}
		if m.FileMatch != "ok" {
			bad = append(bad, m.Name)
		}
	}
	return bad
}

// findSelfMatch 在成员列表中找自己：返回 (fileMatch, 是否找到)。
func findSelfMatch(ms []MemberInfo) (string, bool) {
	for _, m := range ms {
		if m.Name == myName {
			return m.FileMatch, true
		}
	}
	return "", false
}

// updateVerifyStateFromMsg 用 hello / members 消息更新房间级校验状态（Issue #18）。
// 只更新消息里实际携带的字段：host/verifyMode/ref* 允许为空（旧房间/旧服务端不携带）。
func updateVerifyStateFromMsg(m Msg) verifyStateSnapshot {
	verifyMu.Lock()
	if m.Host != "" {
		roomHost = m.Host
	}
	if m.VerifyMode != "" {
		if norm := normalizeVerifyMode(m.VerifyMode); norm != "" {
			verifyMode = norm
		}
	}
	if verifyMode == "" {
		verifyMode = VerifyModeStrict
	}
	// 参考片源：members/hello 每轮都会带房间当前参考；空值表示房间尚无参考。
	// 只有携带了 members/hello 这类"完整状态"消息时才允许清空旧参考。
	if m.Type == "hello" || m.Type == "members" {
		refFile = m.RefFile
		refHash = normalizeFileHash(m.RefHash)
		refDuration = m.RefDuration
		refSize = m.RefSize
		// Issue #16：房间片源世代与最近切换者（旧服务端不携带 → 保持原值，不清空）。
		if m.VideoEpoch > 0 {
			videoEpoch = m.VideoEpoch
		}
		if m.RefSwitcher != "" {
			refSwitcher = m.RefSwitcher
		}
	}
	if len(m.Members) > 0 || m.Type == "hello" || m.Type == "members" {
		mismatchedNames = onlineMismatched(m.Members)
		if self, ok := findSelfMatch(m.Members); ok {
			myFileMatch = self
		} else if myFileMatch == "" {
			myFileMatch = "pending"
		}
	} else if myFileMatch == "" {
		myFileMatch = "pending"
	}
	s := verifyStateSnapshot{
		RoomHost:    roomHost,
		VerifyMode:  verifyMode,
		RefFile:     refFile,
		RefHash:     refHash,
		RefDuration: refDuration,
		RefSize:     refSize,
		MyFileMatch: myFileMatch,
		VideoEpoch:  videoEpoch,
		RefSwitcher: refSwitcher,
	}
	if len(mismatchedNames) > 0 {
		s.MismatchedNames = append([]string(nil), mismatchedNames...)
	}
	verifyMu.Unlock()
	return s
}

// resetVerifyState 清空房间级校验状态（测试用）。
func resetVerifyState() {
	verifyMu.Lock()
	roomHost = ""
	verifyMode = ""
	refFile = ""
	refHash = ""
	refDuration = 0
	refSize = 0
	myFileMatch = ""
	mismatchedNames = nil
	videoEpoch = 0
	refSwitcher = ""
	switchPromptedEpoch = 0
	verifyMu.Unlock()
	fileInfoMu.Lock()
	hasLastFileInfo = false
	lastFileInfo = fileInfoSnapshot{}
	fileInfoMu.Unlock()
}

// setLocalFileHash 设置本地片源 Quick Hash 与大小（启动时计算一次）。
func setLocalFileHash(hash string, size int64) {
	localFileHash.Store(normalizeFileHash(hash))
	localFileSize.Store(size)
}

// resetLocalFileHash 清空本地片源哈希（测试用）。
func resetLocalFileHash() {
	localFileHash.Store("")
	localFileSize.Store(0)
}

// localHash 返回本机已计算的 Quick Hash（空串表示未计算/失败）。
func localHash() string {
	s, _ := localFileHash.Load().(string)
	return s
}

// reportMemberState 立刻把成员状态告诉服务器（有变化才发）。
// 不这么做的话，界面上"谁在播放"要等下一次心跳（5 秒）才更新，
// 观感上就是"操作完了对面半天没反应"。
func reportMemberState(st string) {
	if cur, _ := lastMemberState.Load().(string); cur == st {
		return
	}
	lastMemberState.Store(st)
	sendMsg(Msg{Type: "memberState", State: st})
}

func sendMsg(m Msg) {
	wsMu.Lock()
	defer wsMu.Unlock()
	if ws == nil {
		return
	}
	data, _ := json.Marshal(m)
	ws.WriteMessage(websocket.TextMessage, data)
}

// ---------- mpv 事件 → 服务器 ----------

func handlePropertyChange(id int, name string, data json.RawMessage) {
	switch name {
	case "pause":
		var paused bool
		if err := json.Unmarshal(data, &paused); err != nil {
			return
		}
		if !helloRecv.Load() {
			return
		}
		// 与房间当前状态一致 → 回声或播放器启动期的延迟事件，不上报。
		// 这里靠状态比对而不是时间窗：时间窗会把用户紧跟其后的操作一起吞掉。
		if cur, _ := roomState.Load().(string); (paused && cur == "paused") || (!paused && cur == "playing") {
			return
		}
		pos, ok := posOrLast()
		if !ok {
			log.Printf("%s 读不到播放位置，已跳过本次状态上报（避免把全房间拉回片头）", yellow("[警告]"))
			return
		}
		if paused {
			roomState.Store("paused")
			log.Printf("%s 你暂停了 @%.1fs", cyan("[本地]"), pos)
			sendMsg(Msg{Type: "pause", Position: pos})
			reportMemberState("paused")
		} else {
			// Issue #18 本地播放拦截：房间已建立参考片源且任一在线成员 fileMatch != "ok" 时，
			// 立即把 mpv 弹回暂停，打印醒目警告（点名不一致成员与校验模式），且绝不发送 play。
			if vs := getVerifyState(); vs.blocksPlay() {
				interceptLocalPlay(vs)
				return
			}
			roomState.Store("playing")
			log.Printf("%s 你播放了 @%.1fs", cyan("[本地]"), pos)
			sendMsg(Msg{Type: "play", Position: pos, Rate: rateOrLast()})
			reportMemberState("playing")
		}
	case "speed":
		// speed 事件代表 mpv 已实际接受的倍速，优先缓存这个可信值。
		var rate float64
		if json.Unmarshal(data, &rate) == nil && validPlaybackRate(rate) {
			lastGoodRate.Store(rate)
		}
	case "paused-for-cache":
		var p bool
		json.Unmarshal(data, &p)
		if p == lastCachePause {
			return
		}
		lastCachePause = p
		if p {
			sendMsg(Msg{Type: "memberState", State: "buffering"})
		} else if !p {
			paused := mpv.isPaused()
			if !paused {
				sendMsg(Msg{Type: "memberState", State: "playing"})
			}
		}
	}
}

// handleMpvSeekEvent 处理 mpv 的 seek 事件。
//
// 关键教训（v0.4）：**不能**用事件自带的 playback-time 当跳转目标。
// 实测把进度拖到 150s，事件里的 playback-time 仍是 0（mpv 在跳转完成前就发了事件），
// 照它上报 → 服务端把房间位置改成 0 → 全房间跳片头。
// 正确做法是等 mpv 的 seeking 变 false 之后再读 time-pos。
func handleMpvSeekEvent(playbackTime float64) {
	if !helloRecv.Load() {
		return
	}
	// 程序性跳转期间一律不回报（我们自己的 seek，或刚应用完远端指令）
	if time.Now().UnixMilli() < progSeekUntil.Load() {
		if !math.IsNaN(playbackTime) && playbackTime >= 0 {
			lastGoodPos.Store(playbackTime)
		}
		return
	}
	// 同一时刻只跑一个上报流程，避免 mpv 连发多个 seek 事件造成重复上报
	if !seekReporting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer seekReporting.Store(false)
		reportUserSeek()
	}()
}

// reportUserSeek 等 seek 真正落地后，把准确位置报给服务器。
func reportUserSeek() {
	// 等 mpv 结束跳转（最多 ~1.2s），seeking=false 时 time-pos 才是目标位置
	for i := 0; i < 12; i++ {
		if seeking, ok := mpv.getBool("seeking"); !ok || !seeking {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	pos, ok := mpv.getFloatOK("time-pos")
	if !ok || pos < 0 || math.IsNaN(pos) || math.IsInf(pos, 0) {
		return
	}
	// 同位置 1 秒内不重复上报
	if v, ok := lastReportedSeek.Load().(float64); ok && abs(v-pos) < 1.0 {
		return
	}
	lastReportedSeek.Store(pos)
	lastGoodPos.Store(pos)
	log.Printf("%s 你跳转到了 %.1fs", cyan("[本地]"), pos)
	sendMsg(Msg{Type: "seek", Position: pos})
}

// ---------- 片源一致性拦截（Issue #18） ----------

// mismatchSummaryText 生成"昵称(状态)"列表，与服务器文案风格一致。
func (s verifyStateSnapshot) mismatchSummaryText() string {
	if len(s.MismatchedNames) == 0 {
		return ""
	}
	return strings.Join(s.MismatchedNames, "、")
}

// mismatchWarningText 生成面向用户的片源校验未通过提示：点名成员与当前校验模式。
func (s verifyStateSnapshot) mismatchWarningText() string {
	return "片源校验未通过，无法播放（当前模式：" + verifyModeLabel(s.VerifyMode) + "）；" +
		"以下成员片源不一致或尚未上报：" + s.mismatchSummaryText()
}

// interceptLocalPlay 拦截本地发起的播放：立即把 mpv 弹回暂停、打印醒目警告，不发 play。
func interceptLocalPlay(vs verifyStateSnapshot) {
	roomState.Store("paused")
	if mpv != nil {
		mpv.cmd("set_property", "pause", true)
	}
	text := vs.mismatchWarningText()
	printFileMismatchWarning(text)
	log.Printf("%s %s", red("[拦截]"), red(text))
}

// refuseRemotePlay 拒绝跟随远端播放：保持本地暂停、打印醒目警告。
func refuseRemotePlay(vs verifyStateSnapshot) {
	if mpv != nil {
		mpv.cmd("set_property", "pause", true)
	}
	text := "自己的片源校验未通过，已拒绝跟随播放（当前模式：" + verifyModeLabel(vs.VerifyMode) + "）"
	printFileMismatchWarning(text)
	log.Printf("%s %s", red("[拦截]"), red(text))
}

// handleFileMismatchSync 处理 sync{state:"paused", reason:"fileMismatch"}：
// 服务端因片源不一致自动暂停或拦截了 play，清晰提示用户。
func handleFileMismatchSync(m Msg) {
	vs := getVerifyState()
	who := "片源不一致"
	if len(vs.MismatchedNames) > 0 {
		who = "片源不一致成员：" + vs.mismatchSummaryText()
	}
	op := ""
	if m.Operator != "" {
		op = "（操作者：" + m.Operator + "）"
	}
	log.Printf("%s %s", red("[片源不一致]"), red("房间已暂停："+who+"；模式："+verifyModeLabel(vs.VerifyMode)+op))
	// 本地必须保持暂停（不被任何竞争中的播放事件带跑）。
	if mpv != nil {
		mpv.cmd("set_property", "pause", true)
	}
}

// ---------- 房内换片（Issue #16） ----------

// ReasonSwitchVideo 是 sync 的 reason 值：房间内有人发起 switchVideo（换片）。
// 收到它的成员应暂停并把播放器定位到 0，再等用户选新片（只发 fileInfo 对齐，不再发 switchVideo）。
const ReasonSwitchVideo = "switchVideo"

// switchVideoSettle 是换片后抑制本地事件回声的窗口：
// mpv 的 loadfile / seek 0 / pause 会触发 pause、seek 等本地事件，必须屏蔽掉，
// 否则会误发 pause/seek/play 把房间位置或状态带偏。
const switchVideoSettle = 1200 * time.Millisecond

// shouldInitiateSwitchVideo 判断用户主动选了新视频时应该发 switchVideo（发起换片）
// 还是 fileInfo（对齐当前房间参考）。规则（docs/02-同步协议.md §13.5）：
//   - 自己当前不是 "ok"（pending 或 mismatch），且房间已有参考、且参考不是自己切换的
//     （refSwitcher != myName）→ false：只发 fileInfo 对齐新参考，不重置全房间、不递增 videoEpoch；
//   - 其余情况（自己 ok、自己就是 refSwitcher、房间还没有参考）→ true：发 switchVideo。
func shouldInitiateSwitchVideo(myName string) bool {
	vs := getVerifyState()
	if vs.MyFileMatch != "ok" && vs.hasRef() && vs.RefSwitcher != myName {
		return false
	}
	return true
}

// handleSwitchVideoSync 处理 sync{state:"paused", position:0, reason:"switchVideo"}：
// 别的成员发起了房内换片。只暂停并把 mpv 定位到 0（不断开房间/语音连接），
// 打印醒目提示让用户用 switch <新视频路径> 选对应视频（之后只发 fileInfo 对齐）。
func handleSwitchVideoSync(m Msg) {
	// 先抑制回声：pause / seek 事件推到"已暂停@0"状态，不被当成用户操作上报。
	progSeekUntil.Store(time.Now().Add(switchVideoSettle).UnixMilli())
	roomState.Store("paused")
	lastGoodPos.Store(0.0)
	lastReportedSeek.Store(0.0)
	resetSeekReporting()
	// 记录新片源世代与切换者（sync 只携带 file / videoEpoch / operator，
	// 不带 refSize/refDuration/refHash —— 完整参考明细以随后到达的 members 广播为准）。
	// 参考文件变化时先清掉旧参考明细，避免把旧片的 duration/hash 误当成新片的。
	verifyMu.Lock()
	if m.VideoEpoch > 0 {
		videoEpoch = m.VideoEpoch
	}
	if m.Operator != "" {
		refSwitcher = m.Operator
	}
	if m.File != "" && m.File != refFile {
		refFile = m.File
		refDuration = 0
		refSize = 0
		refHash = ""
	}
	verifyMu.Unlock()
	// 自己尚未为新片源对齐（pending），防抖：同一世代对 members 的"待重新选片"提示只打一次。
	verifyMu.Lock()
	myFileMatch = "pending"
	promptedEpoch := 0
	switch {
	case m.VideoEpoch > 0:
		promptedEpoch = m.VideoEpoch
	case videoEpoch > 0:
		promptedEpoch = videoEpoch
	default:
		promptedEpoch = -1 // -1 = 尚无世代信息的旧服务端
	}
	alreadyPrompted := switchPromptedEpoch == promptedEpoch && promptedEpoch != 0
	switchPromptedEpoch = promptedEpoch
	verifyMu.Unlock()
	if mpv != nil {
		mpv.cmd("set_property", "pause", true)
		mpv.cmd("seek", 0, "absolute")
	}
	who := m.Operator
	if who == "" {
		who = "其他成员"
	}
	file := m.File
	if file == "" {
		file = getVerifyState().RefFile
	}
	if file == "" {
		file = "（未知文件）"
	}
	if alreadyPrompted {
		// 同一世代的 members 广播重复触发：只打印一条简短提示。
		log.Printf("%s %s 切换了新视频「%s」（世代 %d），请输入 switch <新视频路径> 选择对应视频",
			magenta("[换片]"), who, file, promptedEpoch)
		return
	}
	text := who + " 切换了新视频「" + file + "」，请输入 switch <新视频路径> 选择对应视频"
	log.Printf("%s %s", magenta("[换片]"), text)
	printSwitchVideoNotice(text)
}

// resetSeekReporting 清掉"本地 seek 上报进行中"标记（换片/对齐后旧的上报流程作废）。
func resetSeekReporting() {
	seekReporting.Store(false)
}

// notifyPendingSwitchPrompt 在 members 广播后发现"房间有参考、自己 pending（待重新选片）、
// 且参考不是自己切换的"时，打印一次提示；同一片源世代只打印一次（与 handleSwitchVideoSync 共享防抖标记）。
// 只在 videoEpoch > 1（房间确实换过片）时触发，兼容旧房间/旧服务端。
func notifyPendingSwitchPrompt(vs verifyStateSnapshot) {
	if vs.MyFileMatch != "pending" || !vs.hasRef() || vs.RefSwitcher == myName || vs.VideoEpoch <= 1 {
		return
	}
	// 自己已选过新片源但服务端尚未把 members 刷回来：不重复提示。
	if fileMatchesRef(vs) {
		return
	}
	verifyMu.Lock()
	if switchPromptedEpoch == vs.VideoEpoch {
		verifyMu.Unlock()
		return
	}
	switchPromptedEpoch = vs.VideoEpoch
	verifyMu.Unlock()
	who := vs.RefSwitcher
	if who == "" {
		who = "其他成员"
	}
	file := vs.RefFile
	if file == "" {
		file = "（未知文件）"
	}
	text := who + " 切换了新视频「" + file + "」，请输入 switch <新视频路径> 选择对应视频"
	log.Printf("%s %s", magenta("[换片]"), text)
	printSwitchVideoNotice(text)
}

// fileMatchesRef 本地片源是否已与房间参考一致（按当前校验模式：strict 比哈希，lenient 比时长）。
func fileMatchesRef(vs verifyStateSnapshot) bool {
	fileStateMu.Lock()
	localFile := strings.ToLower(strings.TrimSpace(localHash()))
	fileStateMu.Unlock()
	if localFile == "" {
		return false
	}
	if strings.EqualFold(vs.VerifyMode, VerifyModeLenient) {
		return false // lenient 以时长为准，本地无法仅凭哈希判断已对齐
	}
	return vs.RefHash != "" && localFile == vs.RefHash
}

// currentDurationOf 读取指定 mpv 客户端当前已加载文件的时长（秒）；读不到返回 0。
// 显式传客户端而不是读全局 mpv：后台补报会挂起等待，期间不能因为全局 mpv 被替换而读错播放器。
func currentDurationOf(client *MpvClient) float64 {
	if client == nil {
		return 0
	}
	dur := client.getFloat("duration")
	if dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
		return 0
	}
	return dur
}

// waitForNewFileDurationOf 等 mpv 已切换到 path 并读出其时长：
//  1. 先轮询 get_property path，直到它等于 path（loadfile 是异步的，path 变了才说明新文件已开始加载）；
//  2. 再读 duration，读到 > 0 返回；超时返回 0。
//
// 不先确认 path 就直接读 duration 会拿到旧文件的时长 —— 换片后上报的时长就错了。
// client 为 nil 时返回 0。
func waitForNewFileDurationOf(client *MpvClient, path string, max time.Duration) float64 {
	if client == nil {
		return 0
	}
	deadline := time.Now().Add(max)
	sawNewPath := false
	for {
		if !sawNewPath {
			if cur, _ := client.get("path"); len(cur) > 0 {
				var p string
				if json.Unmarshal(cur, &p) == nil && p != "" {
					// mpv 的 path 可能与传入路径大小写/分隔符不完全一致，按规范化比较。
					if strings.EqualFold(filepath.Clean(p), filepath.Clean(path)) {
						sawNewPath = true
					}
				}
			}
		}
		if sawNewPath {
			if dur := currentDurationOf(client); dur > 0 {
				return dur
			}
		}
		if !time.Now().Before(deadline) {
			return 0
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// switchVideoResult 描述一次 performSwitchVideo 的结果，便于测试与日志。
type switchVideoResult struct {
	Path          string
	File          string
	Size          int64
	Duration      float64
	FileHash      string
	Initiated     bool
	Loaded        bool // 是否向 mpv 下发了 loadfile（mpv == nil 时不发）
	DurationReady bool // 上报时是否已读到新片源时长；false 表示已安排 duration 读出后补 fileInfo
}

// performSwitchVideo 在房间内切换本地视频（Issue #16）：
//  1. 校验路径是存在的普通文件，计算 Quick Hash 与大小；
//  2. 按 shouldInitiateSwitchVideo 决定发 switchVideo（发起换片）还是 fileInfo（对齐房间参考）；
//  3. 通过已有 mpv IPC 下发 loadfile <path> replace（不重启 mpv、不断开 WS/语音连接），
//     立即 pause=true、把 lastGoodPos 归 0、更新本地文件/hash 状态；
//  4. 读取新片源时长（最多等一小会儿）；仍读不到就先发 duration=0 的 switchVideo/fileInfo，
//     等 mpv 的 duration 属性可读后补发一次 fileInfo（服务端对 refSwitcher 会更新 refDuration）。
//  5. 返回结果，由调用方打印确认信息。
func performSwitchVideo(rawPath string) (switchVideoResult, error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return switchVideoResult{}, errors.New("请输入要切换的视频路径：switch <视频路径>")
	}
	info, err := os.Stat(path)
	if err != nil {
		return switchVideoResult{}, fmt.Errorf("找不到文件: %s", path)
	}
	if info.IsDir() {
		return switchVideoResult{}, fmt.Errorf("这是一个文件夹，不是视频文件: %s", path)
	}
	initiate := shouldInitiateSwitchVideo(myName)
	hash, size, err := computeQuickHashFile(path)
	if err != nil {
		return switchVideoResult{}, fmt.Errorf("计算片源哈希失败（%s）: %v", path, err)
	}

	res := switchVideoResult{Path: path, File: filepath.Base(path), Size: size, FileHash: hash, Initiated: initiate}

	// 1. 先让 mpv 切到新文件（沿用已有 IPC 连接，不重启播放器、不重连 WS）。
	if mpv != nil {
		// 抑制窗口：loadfile 引发的 seek/pause 事件不要被当成用户操作上报。
		progSeekUntil.Store(time.Now().Add(switchVideoSettle).UnixMilli())
		roomState.Store("paused")
		lastGoodPos.Store(0.0)
		lastReportedSeek.Store(0.0)
		resetSeekReporting()
		// 用 cmdAsync + reply_userdata：mpv 播放新文件后立即进入探测，不等它回执，
		// 才能马上把 pause=true 下发过去（否则新文件会先闪一下/放出声音）。
		_ = mpv.cmdAsync(1, "loadfile", path, "replace")
		_ = mpv.cmd("set_property", "pause", true)
		res.Loaded = true
		// 新片源立即对齐：lastGoodPos 归 0、本地文件/哈希状态更新为新片源。
		progSeekUntil.Store(time.Now().Add(switchVideoSettle).UnixMilli())
	}
	fileStateMu.Lock()
	filePath = path
	setLocalFileHash(hash, size)
	resetFileInfoCache()
	fileStateMu.Unlock()

	// 2. 读取时长：等 mpv 真正切到新文件（path 变化）并读出 duration，最多 ~1.2s。
	//    不能直接读 duration —— loadfile 异步，读到的是旧文件的时长。
	//    读不到就先发 duration=0，等 mpv 的 duration 迟到后补发 fileInfo
	//    （服务端按 refSwitcher 更新 refDuration；对齐者补报自己的 fileInfo 以通过校验）。
	dur := waitForNewFileDurationOf(mpv, path, 1200*time.Millisecond)
	res.Duration = dur

	// 3. 上报。switchVideo：房间参考更新为新片源并重置 paused@0；fileInfo：只对齐当前参考。
	if initiate {
		sendMsg(Msg{
			Type:     "switchVideo",
			File:     res.File,
			Size:     size,
			Duration: dur,
			FileHash: hash,
		})
		progSeekUntil.Store(time.Now().Add(switchVideoSettle).UnixMilli())
	} else {
		sendFileInfoNow(Msg{
			Type:     "fileInfo",
			File:     res.File,
			Size:     size,
			Duration: dur,
			FileHash: hash,
		})
		// 对齐房间参考：本地转为待服务端校验（随后 members 广播给出 ok/mismatch）。
		verifyMu.Lock()
		myFileMatch = "pending"
		verifyMu.Unlock()
	}
	res.DurationReady = dur > 0
	if dur <= 0 && mpv != nil {
		// 时长还没读出来：在后台等 mpv 的 duration 就绪后补一次 fileInfo。
		// 记下当前 WS 连接与 mpv 客户端：等待期间若已断线重连/换了连接/播放器，旧补报作废。
		wsMu.Lock()
		conn := ws
		wsMu.Unlock()
		client := mpv
		go followUpFileInfoAfterSwitch(res, conn, client)
	}
	return res, nil
}

// followUpFileInfoAfterSwitch 在 switchVideo/fileInfo 的 duration=0 上报之后，
// 等 mpv 把新文件时长读出来（最多 ~6s），补发一次 fileInfo 补齐 duration。
// 该补报对服务端意味着：
//   - 发起者是 refSwitcher 且世代已对齐 → 更新房间参考的 refDuration；
//   - 对齐者 → 更新自己的 fileInfo，使 strict/lenient 校验能正常通过。
func followUpFileInfoAfterSwitch(res switchVideoResult, conn *websocket.Conn, client *MpvClient) {
	dur := waitForNewFileDurationOf(client, res.Path, 6*time.Second)
	if dur <= 0 {
		log.Printf("%s 仍未读到新片源时长（%s），可稍后重新输入 switch 重试", yellow("[警告]"), res.File)
		return
	}
	fileStateMu.Lock()
	stillCurrent := filePath == res.Path
	fileStateMu.Unlock()
	if !stillCurrent {
		// 等待期间用户又切了别的文件：旧的补报作废。
		return
	}
	// 连接已换（断线重连）或已关闭：旧的补报作废。
	wsMu.Lock()
	sameConn := ws != nil && ws == conn
	wsMu.Unlock()
	if !sameConn {
		return
	}
	sendFileInfoNow(Msg{
		Type:     "fileInfo",
		File:     res.File,
		Size:     res.Size,
		Duration: dur,
		FileHash: res.FileHash,
	})
	log.Printf("%s 已补报新片源时长 %.1fs（%s）", cyan("[换片]"), dur, res.File)
}

// resetFileInfoCache 清空 fileInfo 去重快照：换片后必须允许新片源的 fileInfo 正常发出。
// 调用方需持有 fileStateMu（或确保没有并发的 sendFileInfo 快照）。
func resetFileInfoCache() {
	fileInfoMu.Lock()
	hasLastFileInfo = false
	lastFileInfo = fileInfoSnapshot{}
	fileInfoGen++
	fileInfoMu.Unlock()
}

// sendFileInfoNow 立即发送 fileInfo 并更新去重快照（不做 500ms 延时、不做相同内容跳过）。
// 换片/对齐场景必须立刻上报新片源信息；去重快照同步更新，避免随后的定时 sendFileInfo 重复发。
func sendFileInfoNow(m Msg) {
	fileInfoMu.Lock()
	lastFileInfo = fileInfoSnapshot{File: m.File, Size: m.Size, Duration: m.Duration, FileHash: m.FileHash}
	hasLastFileInfo = true
	fileInfoMu.Unlock()
	sendMsg(m)
}

// handleServerError 处理服务端 error 消息：FILE_MISMATCH / HOST_ONLY 给出醒目提示。
func handleServerError(m Msg) {
	switch m.Code {
	case CodeFileMismatch:
		vs := getVerifyState()
		text := m.Error
		if text == "" {
			text = vs.mismatchWarningText()
		}
		log.Printf("%s %s", red("[片源不一致]"), red(text))
		if mpv != nil {
			mpv.cmd("set_property", "pause", true)
		}
	case CodeHostOnly:
		text := m.Error
		if text == "" {
			text = "只有房主可以修改校验模式"
		}
		log.Printf("%s %s", yellow("[仅房主]"), yellow(text))
	default:
		log.Printf("%s %s", red("[错误]"), red(m.Error))
	}
}

// ---------- 服务器消息 → mpv ----------

func applyRemoteState(state string, pos, rate float64, reason string) {
	prev, _ := roomState.Load().(string)
	stateChanged := prev != state
	// Issue #18 远端播放拦截：自己的片源校验未通过时，拒绝跟随远端 playing，
	// 保持暂停并给出警告（不 unpause）。
	if state == "playing" {
		if vs := getVerifyState(); vs.MyFileMatch != "ok" {
			roomState.Store("paused")
			refuseRemotePlay(vs)
			reportMemberState("paused")
			return
		}
	}
	roomState.Store(state) // 先更新，后面 mpv 的回声会被状态比对挡住
	if pos < 0 {
		pos = 0
	}
	// 纠偏阈值分档：播放/暂停切换要跟手（0.5s），
	// 而纯粹的位置同步没必要为 0.4 秒的误差去做精确 seek —— 那会打断播放，
	// 手感上就是"一卡一卡、不如以前丝滑"。
	needSeek := false
	if cur, ok := mpv.getFloatOK("time-pos"); ok && !math.IsNaN(cur) {
		threshold := 0.5
		if !stateChanged {
			threshold = 1.5
		}
		needSeek = abs(cur-pos) > threshold
	}
	if needSeek {
		// 开启抑制窗口，覆盖 mpv 一次 seek 连发的多个事件（含 0 中间态）
		progSeekUntil.Store(time.Now().Add(1500 * time.Millisecond).UnixMilli())
		mpv.cmd("seek", pos, "absolute+exact")
	}
	// 无条件设置、幂等执行：mpv 对"设置成相同值"不会产生 property-change，
	// 所以不需要先查询（而查询布尔属性以前还会因为类型解错而永远读到 false，
	// 导致"播放"分支根本不执行，远端一放音本端就不动）。
	if state == "playing" {
		mpv.cmd("set_property", "pause", false)
		if rate > 0 && abs(rate-mpv.getFloat("speed")) > 0.01 {
			mpv.cmd("set_property", "speed", rate)
		}
	} else {
		mpv.cmd("set_property", "pause", true)
	}
	// 跟上远端后立刻回报自己的成员状态，别让成员列表等到下一次心跳
	reportMemberState(state)
	log.Printf("%s %s → %s @%.1fs", magenta("[同步]"), reason, stateLabel(state), pos)
}

func stateLabel(s string) string {
	if s == "playing" {
		return "播放"
	}
	return "暂停"
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// posOrLast 取"可以安全广播出去"的播放位置。
//
//  1. 优先向 mpv 查询 time-pos；
//  2. 查询失败（超时 / 返回 null / mpv 正在精确 seek 顾不上回话）时，
//     退回最近一次成功读到的值；
//  3. 连历史值都没有（刚启动）才返回 false，让调用方跳过这次上报。
//
// 绝不能在失败时返回 0：对端会认为"对方跳到了片头"，跟着 seekTo(0)。
func posOrLast() (float64, bool) {
	if v, ok := mpv.getFloatOK("time-pos"); ok && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
		lastGoodPos.Store(v)
		return v, true
	}
	if v, ok := lastGoodPos.Load().(float64); ok {
		return v, true
	}
	return 0, false
}

func validPlaybackRate(rate float64) bool {
	return rate > 0 && rate < 8 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

// rateOrLast 返回可以安全上报的倍速。
// 优先读取 mpv 当前值；读取竞争/失败时使用最近一次实际观测到的有效值；
// 只有启动后从未获得任何可信倍速时才使用协议默认值 1.0。
func rateOrLast() float64 {
	if rate, ok := mpv.getFloatOK("speed"); ok && validPlaybackRate(rate) {
		lastGoodRate.Store(rate)
		return rate
	}
	if rate, ok := lastGoodRate.Load().(float64); ok && validPlaybackRate(rate) {
		log.Printf("%s 读取 mpv 当前倍速失败，使用最近可信倍速 %.2f", yellow("[警告]"), rate)
		return rate
	}
	log.Printf("%s 尚无可用倍速，本次使用协议默认值 1.00", yellow("[警告]"))
	return 1.0
}

// ---------- WebSocket 读循环 ----------

func wsReadLoop() {
	for {
		wsMu.Lock()
		c := ws
		wsMu.Unlock()
		if c == nil {
			return
		}
		_, data, err := c.ReadMessage()
		if err != nil {
			log.Printf("%s 与服务器连接断开: %v，10 秒后重连…", yellow("[断线]"), err)
			reconnect()
			continue
		}
		var m Msg
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		switch m.Type {
		case "hello":
			helloOnce.Do(func() { helloRecv.Store(true) })
			roomCode = m.Room
			// 重连成功后不再弹房间横幅，也不再把"已存在/新建"误报给用户。
			first := !joined.Swap(true)
			if first {
				printRoomBanner(m.Room, m.Created, requestedRoom, roomAction)
			}
			// Issue #18：先用 hello 携带的 host/verifyMode/ref*/members 更新校验状态，
			// 再决定是否同步播放状态（避免被片源校验未通过时误播放）。
			vs := updateVerifyStateFromMsg(m)
			printMemberList(m.Members, vs.VerifyMode)
			log.Printf("%s 成员: %s，状态: %s @%.1fs",
				green("[房间]"), namesOf(m.Members), stateLabel(m.State), m.Position)
			logVerifyStatus(vs)
			applyRemoteState(m.State, m.Position, m.Rate, "进入房间同步")
		case "sync":
			if m.Operator == myName {
				continue
			}
			if m.Reason == "fileMismatch" {
				handleFileMismatchSync(m)
				applyRemoteState("paused", m.Position, m.Rate, "片源不一致自动暂停")
				continue
			}
			// Issue #16：别人发起了房内换片。只暂停并定位到 0，不断开房间/语音连接，
			// 等用户用 switch <新视频路径> 选择对应视频（之后只发 fileInfo 对齐）。
			if m.Reason == ReasonSwitchVideo {
				handleSwitchVideoSync(m)
				continue
			}
			applyRemoteState(m.State, m.Position, m.Rate, m.Operator+"操作")
		case "forceSeek":
			applyRemoteState(playStateOf(), m.Position, 0, "服务器纠偏")
		case "members":
			vs := updateVerifyStateFromMsg(m)
			printMemberList(m.Members, vs.VerifyMode)
			log.Printf("%s %s", cyan("[成员]"), namesOf(m.Members))
			logVerifyStatus(vs)
			// Issue #16：房间已有新片源世代，而自己还没对齐（pending）且不是自己切换的
			// → 提示用户用 switch <新视频路径> 选择对应视频（同一世代只提示一次）。
			notifyPendingSwitchPrompt(vs)
		case "join":
			log.Printf("%s %s 加入了房间", green("[成员]"), m.Name)
		case "leave":
			log.Printf("%s %s 离开了房间", dim("[成员]"), m.Name)
		case "error":
			// error 是非致命错误（限流、FILE_MISMATCH、HOST_ONLY 等），不能退出程序。
			handleServerError(m)
		case "joinError":
			printJoinError(m.Error, requestedRoom, roomAction)
			os.Exit(1)
		}
	}
}

// printJoinError 把服务端 joinError 清楚展示给用户：红色错误行 + 针对常见失败的下一步提示。
func printJoinError(errText, requested string, action RoomAction) {
	log.Printf("%s %s", red("[错误]"), red(errText))
	hint := ""
	switch {
	case strings.Contains(errText, "房间已存在"):
		hint = "该房间已存在。请换一个房间名重新创建，或选择「加入房间」进别人的房间。"
	case strings.Contains(errText, "房间不存在"):
		hint = "请确认朋友发给你的房间名是否正确（英文不区分大小写，最多 6 个字符）。"
	case strings.Contains(errText, "请输入房间名"), strings.Contains(errText, "房间名最多"):
		hint = "房间名需 1~6 个字符，仅支持中文、英文字母和数字。"
	case strings.Contains(errText, "wrong room password"):
		hint = "房间密码不对，请和房主确认后重新启动。"
	case strings.Contains(errText, "room full"):
		hint = "房间已满（最多 5 人），请稍后再试。"
	case strings.Contains(errText, "name already taken"):
		hint = "这个昵称已经有人在用，请换一个昵称重新启动。"
	}
	if hint == "" && requested != "" && action == ActionJoin {
		hint = "请核对房间名「" + requested + "」是否正确。"
	}
	if hint != "" {
		log.Printf("%s %s", yellow("[提示]"), hint)
	}
}

// namesOf 生成成员列表展示文本：昵称(状态)[房主][片源一致性]。
// 格式示例：A(playing)[房主][一致]、B(paused)[不一致]。
func namesOf(ms []MemberInfo) string {
	var b strings.Builder
	for i, m := range ms {
		if i > 0 {
			b.WriteString("、")
		}
		fmt.Fprintf(&b, "%s(%s)", m.Name, m.State)
		if m.IsHost {
			b.WriteString("[房主]")
		}
		if m.FileMatch != "" {
			fmt.Fprintf(&b, "[%s]", fileMatchLabel(m.FileMatch))
		}
	}
	return b.String()
}

// logVerifyStatus 打印房间校验状态摘要：房主徽标、校验模式、自己的片源一致性。
func logVerifyStatus(vs verifyStateSnapshot) {
	hostBadge := ""
	if vs.RoomHost != "" {
		if vs.RoomHost == myName {
			hostBadge = "（房主：你）"
		} else {
			hostBadge = "（房主：" + vs.RoomHost + "）"
		}
	}
	log.Printf("%s 校验模式：%s%s，你的片源：%s",
		cyan("[校验]"), verifyModeLabel(vs.VerifyMode), hostBadge, fileMatchLabel(vs.MyFileMatch))
	if vs.hasRef() {
		refName := vs.RefFile
		if refName == "" {
			refName = "（未知文件）"
		}
		log.Printf("%s 参考片源：%s（%.1fs，%d 字节，hash=%s）",
			cyan("[校验]"), refName, vs.RefDuration, vs.RefSize, shortHash(vs.RefHash))
	}
}

// shortHash 取哈希前 12 位用于展示，空串显示 "无"。
func shortHash(h string) string {
	if h == "" {
		return "无"
	}
	if len(h) > 12 {
		return h[:12] + "…"
	}
	return h
}

func playStateOf() string {
	if mpv.isPaused() {
		return "paused"
	}
	return "playing"
}

// ---------- 断线重连 ----------

func reconnect() {
	for i := 0; i < 30; i++ {
		time.Sleep(10 * time.Second)
		log.Printf("%s 第 %d 次尝试…", yellow("[重连]"), i+1)
		c, _, err := websocket.DefaultDialer.Dial(serverURL(), nil)
		if err != nil {
			continue
		}
		wsMu.Lock()
		ws = c
		wsMu.Unlock()
		// 自动重连：action 置空，沿用"房间存在则加入、被回收则重建"的兼容语义。
		// 绝不能再用 "create"：那样服务端会认为你想新建，重连一直失败。
		roomAction = ActionAuto
		joinRoom(c)
		log.Printf("%s 成功", green("[重连]"))
		return
	}
	log.Println(red("[重连] 多次失败，退出"))
	os.Exit(1)
}

// ---------- 配置 ----------

var (
	serverAddr = flag.String("server", defaultServerAddr(), "服务器地址 host:port（默认读取 server.txt / 环境变量 SYNCWATCH_SERVER）")
	nameFlag   = flag.String("name", "", "你的昵称")
	roomFlag   = flag.String("room", "", "房间名（1~6 个字符，中/英/数字；留空则由服务器创建新房间）")
	actionFlag = flag.String("action", "", "进房动作：create=创建房间，join=加入房间（留空则交互选择；指定了 -room 时默认 join）")
	passFlag   = flag.String("password", "", "房间密码")
	fileFlag   = flag.String("file", "", "本地视频文件路径")
	mpvFlag    = flag.String("mpv", "", "mpv.exe 路径（默认自动寻找）")
	// verifyModeFlag 建房时使用的片源校验模式："strict"（默认）或 "lenient"。
	verifyModeFlag = flag.String("verify", "strict", "片源校验模式：strict（严格比对哈希，默认）或 lenient（仅比对时长 ±2s）")
)

// builtinServer 是编译期可注入的内置默认地址：
//
//	go build -ldflags "-X main.builtinServer=1.2.3.4:8995"
//
// build.bat 会自动读取 server.txt 注入，因此分发给别人的 exe 即使没有
// server.txt 也能直连你的服务器。
var builtinServer = "127.0.0.1:8995"

// defaultServerAddr 决定默认服务器地址，优先级：
//  1. 环境变量 SYNCWATCH_SERVER
//  2. 程序同目录的 server.txt（一行 host:port）
//  3. 编译期内置地址（默认是自己服务器；未注入时为回环地址）
//
// 这样换服务器不用改代码重新编译，改 server.txt 即可（该文件不纳入 git）。
func defaultServerAddr() string {
	if v := strings.TrimSpace(os.Getenv("SYNCWATCH_SERVER")); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "server.txt")
		if b, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]); v != "" {
				return v
			}
		}
	}
	return builtinServer
}

func serverURL() string {
	return "ws://" + *serverAddr + "/ws"
}

func joinRoom(c *websocket.Conn) {
	msg := Msg{Type: "join", Name: myName, Password: *passFlag, Action: string(roomAction)}
	// 建房时携带校验模式（仅 create；join 时房间模式由房主决定，服务端忽略）。
	if roomAction == ActionCreate {
		if mode := normalizeVerifyMode(*verifyModeFlag); mode != "" {
			msg.VerifyMode = mode
		}
	}
	// 必须用 roomCode 而不是 *roomFlag：
	// 房间码是运行时交互输入的，*roomFlag（命令行参数）通常是空的。
	// 原来重连时这里传空，服务端就 randomCode() 新建一个房间 ——
	// 表现为"网络抖一下，进度突然回到片头，而且和对方不在一个房间了"。
	if roomCode != "" {
		msg.Room = roomCode
	}
	data, _ := json.Marshal(msg)
	c.WriteMessage(websocket.TextMessage, data)
	// 进房/重连后上报文件信息（含 Quick Hash）；main 阶段不再重复调用。
	sendFileInfo()
}

// buildFileInfoSnapshot 组装当前要上报的 fileInfo 内容（大小取本地哈希时统计的值）。
func buildFileInfoSnapshot() fileInfoSnapshot {
	fileStateMu.Lock()
	defer fileStateMu.Unlock()
	return buildFileInfoSnapshotLocked()
}

// buildFileInfoSnapshotLocked 与 buildFileInfoSnapshot 相同，但要求调用方已持有 fileStateMu。
func buildFileInfoSnapshotLocked() fileInfoSnapshot {
	dur := 0.0
	if mpv != nil {
		dur = mpv.getFloat("duration")
	}
	fp := filePath
	size := localFileSize.Load()
	hash := localHash()
	if size <= 0 && fp != "" {
		if st, err := os.Stat(fp); err == nil {
			size = st.Size()
		}
	}
	return fileInfoSnapshot{
		File:     filepath.Base(fp),
		Size:     size,
		Duration: dur,
		FileHash: hash,
	}
}

// sendFileInfo 上报 fileInfo（含 Size / FileHash）。内容与上次发送完全一致时跳过，
// 避免重复无意义的上报（服务端每轮 fileInfo 都会广播 members）。
func sendFileInfo() {
	// 每次调用都会推进世代：旧的延迟任务（进房时 JoinRoom 排的那份）自动作废，
	// 避免它在之后的换片或新一次 sendFileInfo 之后再补发一份过时的 fileInfo。
	fileInfoMu.Lock()
	fileInfoGen++
	gen := fileInfoGen
	fileInfoMu.Unlock()
	go func() {
		time.Sleep(500 * time.Millisecond)
		fileStateMu.Lock()
		fileInfoMu.Lock()
		if gen != fileInfoGen {
			fileInfoMu.Unlock()
			fileStateMu.Unlock()
			return
		}
		snap := buildFileInfoSnapshotLocked()
		if hasLastFileInfo && snap == lastFileInfo {
			fileInfoMu.Unlock()
			fileStateMu.Unlock()
			return
		}
		lastFileInfo = snap
		hasLastFileInfo = true
		fileInfoMu.Unlock()
		fileStateMu.Unlock()
		sendMsg(Msg{
			Type:     "fileInfo",
			File:     snap.File,
			Duration: snap.Duration,
			Size:     snap.Size,
			FileHash: snap.FileHash,
		})
	}()
}

// computeLocalQuickHash 计算本地视频的 Quick Hash 并缓存到 localFileHash/localFileSize。
// 失败（文件不存在/不可读/lavfi 虚拟源）只记警告，不阻断启动。
func computeLocalQuickHash() {
	if filePath == "" || strings.HasPrefix(filePath, "av://") {
		return
	}
	h, size, err := computeQuickHashFile(filePath)
	if err != nil {
		log.Printf("%s 计算片源哈希失败（将无法通过严格校验）: %v", yellow("[警告]"), err)
		return
	}
	setLocalFileHash(h, size)
	log.Printf("%s 片源指纹：%s（%d 字节，%s）", dim("[指纹]"), shortHash(h), size, filepath.Base(filePath))
}

// parseVerifyModeCommand 解析运行期 stdin 指令 "mode strict" / "mode lenient"。
// 返回 (模式, true) 表示识别到合法的 mode 指令并给出了目标模式；其余输入返回 ("", false)。
// 裸 "mode" 指令按当前模式切换为另一模式（strict ↔ lenient）；"mode <非法值>" 不是合法指令。
func parseVerifyModeCommand(line string) (string, bool) {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(line)))
	if len(fields) == 0 || fields[0] != "mode" {
		return "", false
	}
	if len(fields) >= 2 {
		if m := normalizeVerifyMode(fields[1]); m != "" {
			return m, true
		}
		// 带了参数但不是 strict/lenient → 非法指令。
		return "", false
	}
	// "mode" 后无参数：切换为另一模式（strict ↔ lenient）。
	if strings.EqualFold(getVerifyState().VerifyMode, VerifyModeLenient) {
		return VerifyModeStrict, true
	}
	return VerifyModeLenient, true
}

// applyVerifyModeCommand 处理运行期校验模式切换：仅房主可发送 roomConfig，
// 非房主给出提示（服务端也会回 HOST_ONLY）。
func applyVerifyModeCommand(line string) {
	mode, ok := parseVerifyModeCommand(line)
	if !ok {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "mode") {
			log.Printf("%s 用法：mode strict 或 mode lenient（当前模式：%s）", yellow("[提示]"), verifyModeLabel(getVerifyState().VerifyMode))
		}
		return
	}
	vs := getVerifyState()
	if !isRoomHost() {
		who := vs.RoomHost
		if who == "" {
			who = "（未知）"
		}
		log.Printf("%s 只有房主可以修改校验模式（当前房主：%s）", yellow("[仅房主]"), who)
		return
	}
	sendMsg(Msg{Type: "roomConfig", VerifyMode: mode})
	log.Printf("%s 已请求切换校验模式为：%s", cyan("[校验]"), verifyModeLabel(mode))
}

// parseSwitchCommand 解析运行期 stdin 指令 "switch <视频路径>"（大小写不敏感）。
// 路径可以带双引号（支持带空格的路径，如 switch "D:\movies\ep 02.mkv"），
// 也可以直接写裸路径（如 switch D:\movies\ep02.mkv，保留路径中的空格）。
// 返回 (完整视频路径, true) 表示识别到合法的 switch 指令；"switch" 后无路径返回错误，
// 其它输入返回 ("", false)（不是 switch 指令，交回给 mode 等其它处理器）。
func parseSwitchCommand(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false
	}
	// 取第一个词（switch 本身），保留其后的原始内容（路径里可能有空格）。
	low := strings.ToLower(trimmed)
	const kw = "switch"
	if !strings.HasPrefix(low, kw) {
		return "", false
	}
	rest := trimmed[len(kw):]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '"' {
		// 例如 "switcher ..." 不是 switch 指令。
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	// 带双引号的路径：去掉包裹的双引号（允许引号内带空格）。
	if len(rest) >= 2 && rest[0] == '"' {
		if end := strings.LastIndex(rest, "\""); end > 0 {
			rest = rest[1:end]
		} else {
			rest = rest[1:]
		}
		rest = strings.TrimSpace(rest)
	} else if strings.HasPrefix(rest, "\"") {
		rest = strings.TrimSpace(strings.Trim(rest, `"`))
	}
	if rest == "" || rest == `""` {
		return "", false
	}
	return rest, true
}

// isSwitchCommandLine 判断一行输入是否以 switch 指令开头（用于给出用法提示）。
func isSwitchCommandLine(line string) bool {
	low := strings.ToLower(strings.TrimSpace(line))
	if !strings.HasPrefix(low, "switch") {
		return false
	}
	rest := low[len("switch"):]
	return rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '"'
}

// applySwitchCommand 处理运行期 "switch <视频路径>" 指令：校验文件、计算 Quick Hash、
// 按客户端决策规则发 switchVideo（发起换片）或 fileInfo（对齐参考），并通过已有 mpv IPC
// 下发 loadfile —— 全程不离开房间、不断开 WebSocket/语音连接。
func applySwitchCommand(line string) {
	path, ok := parseSwitchCommand(line)
	if !ok {
		if isSwitchCommandLine(line) {
			log.Printf("%s 用法：switch <新视频路径>（路径带空格时用双引号括起来，如 switch \"D:\\movies\\ep 02.mkv\"）", yellow("[提示]"))
		}
		return
	}
	res, err := performSwitchVideo(path)
	if err != nil {
		log.Printf("%s %s", red("[换片失败]"), red(err.Error()))
		return
	}
	if res.Initiated {
		log.Printf("%s 已切换本地视频并通知全房间：%s（%d 字节，hash=%s）；房间已重置为暂停@0，其他成员会收到换片提示",
			green("[换片]"), res.File, res.Size, shortHash(res.FileHash))
	} else {
		log.Printf("%s 已切换到房间当前参考片源：%s（%d 字节，hash=%s）；已上报对齐，等待服务端校验",
			green("[换片]"), res.File, res.Size, shortHash(res.FileHash))
	}
	if res.Duration > 0 {
		log.Printf("%s 新片源时长 %.1fs", cyan("[换片]"), res.Duration)
	} else {
		log.Printf("%s 新片源时长暂未读出，读出后会自动补报", yellow("[换片]"))
	}
}

// handleStdinLine 分发一行运行期 stdin 指令：switch <视频路径> 或 mode strict|lenient。
func handleStdinLine(line string) {
	if isSwitchCommandLine(line) {
		applySwitchCommand(line)
		return
	}
	applyVerifyModeCommand(line)
}

// startStdinCommandLoop 非阻塞读取 stdin 运行期指令（如 "mode strict" / "mode lenient" / "switch <视频路径>"）。
// stdin 被关闭或为管道时自动结束，不影响主流程。
// 注意：readLine 交互阶段也读同一个 stdinReader，此循环必须在交互结束后才启动。
func startStdinCommandLoop(in io.Reader) {
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 4096), 64*1024)
		for sc.Scan() {
			handleStdinLine(sc.Text())
		}
	}()
}

func findMpv() string {
	if *mpvFlag != "" {
		return *mpvFlag
	}
	if p, err := exec.LookPath("mpv"); err == nil {
		return p
	}
	exeDir, _ := os.Executable()
	dir := filepath.Dir(exeDir)
	for _, cand := range []string{
		filepath.Join(dir, "mpv.exe"),
		filepath.Join(dir, "mpv", "mpv.exe"),
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "mpv"
}

// copyToClipboard 把房间码放进 Windows 剪贴板，方便直接粘给朋友。
// 通过环境变量传值，避免房间码里的特殊字符被 PowerShell 误解析。
// 失败不影响使用（比如极精简系统没有 powershell）。
func copyToClipboard(s string) {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "Set-Clipboard -Value $env:SYNCWATCH_CLIP")
	cmd.Env = append(os.Environ(), "SYNCWATCH_CLIP="+s)
	if err := cmd.Run(); err == nil {
		fmt.Println("  （房间码已复制到剪贴板，可直接 Ctrl+V 发给朋友）")
	}
}

// stdinReader 读整行。原来用 fmt.Scanln 会在空格处截断，
// 而拖进来的视频路径经常带空格（D:\我的 电影\a.mkv），会直接读错文件。
var stdinReader = bufio.NewReader(os.Stdin)

func readLine(def string) string {
	line, err := stdinReader.ReadString('\n')
	if err != nil && line == "" {
		return def
	}
	s := strings.Trim(strings.TrimSpace(line), `"'`)
	if s == "" {
		return def
	}
	return s
}

// ---------- 房间模式交互（Issue #17） ----------

// parseRoomAction 解析 -action 命令行参数（大小写不敏感，trimmed）。
// "" → force=false（未指定，由交互流程决定）；"create"/"join" → 对应动作；
// 其它值返回错误，由调用方提示后退出。
func parseRoomAction(raw string) (action RoomAction, force bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ActionAuto, false, nil
	case "create":
		return ActionCreate, true, nil
	case "join":
		return ActionJoin, true, nil
	default:
		return ActionAuto, false, fmt.Errorf("未知的 -action %q（只能是 create 或 join）", raw)
	}
}

// defaultActionForRoom 决定交互流程的默认动作：用户指定了 -room 时默认"加入房间"，
// 否则默认"创建房间"。
func defaultActionForRoom(roomFlag string) RoomAction {
	if strings.TrimSpace(roomFlag) != "" {
		return ActionJoin
	}
	return ActionCreate
}

// parseModeChoice 解析模式选择输入：回车=默认动作，1=创建，2=加入，其它返回错误。
func parseModeChoice(s string, def RoomAction) (RoomAction, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return def, nil
	case "1", "create":
		return ActionCreate, nil
	case "2", "join":
		return ActionJoin, nil
	default:
		return ActionAuto, fmt.Errorf("请输入 1（创建房间）、2（加入房间），或直接回车")
	}
}

// resolveCreateRoom 计算创建房间时要发送的 room：
// 输入为空 → 返回空（让服务器随机生成 6 位房间码）；否则规范化后校验，非法返回错误。
func resolveCreateRoom(raw string) (code string, err error) {
	code = normalizeRoomCode(raw)
	if code == "" {
		return "", nil
	}
	if err := validateRoomCode(code); err != nil {
		return "", err
	}
	return code, nil
}

// resolveJoinRoom 计算加入房间时要发送的 room：必填且必须合法。
func resolveJoinRoom(raw string) (code string, err error) {
	code = normalizeRoomCode(raw)
	if code == "" {
		return "", errors.New("请输入房间名")
	}
	if err := validateRoomCode(code); err != nil {
		return "", err
	}
	return code, nil
}

// promptRoom 在交互模式下询问"创建/加入"以及房间名，并设置 roomCode / roomAction / requestedRoom。
// 命令行已给出 -action 时不再询问模式，只按该动作补问/校验房间名。
func promptRoom() {
	action, force, err := parseRoomAction(*actionFlag)
	if err != nil {
		log.Fatal(red(err.Error()))
	}
	roomName := *roomFlag
	if !force {
		printStep(3, 4, "房间模式", "选择要做什么：1 = 创建新房间（你就是房主）；2 = 加入朋友的房间")
		for {
			// 标签里直接写选项，少一次困惑；readLine 的默认值按是否已有 -room 决定。
			fmt.Printf("      输入 1/2（直接回车 = %s）：", actionLabelCN(defaultActionForRoom(roomName)))
			action, err = parseModeChoice(readLine(""), defaultActionForRoom(roomName))
			if err == nil {
				break
			}
			fmt.Println(red("      ") + red(err.Error()))
		}
	}
	if action == ActionCreate {
		roomName = promptRoomNameCreate(roomName)
		roomCode = roomName
	} else {
		roomName = promptRoomNameJoin(roomName)
		roomCode = roomName
	}
	roomAction = action
	requestedRoom = roomName
}

// actionLabelCN 模式的中文名，用于提示文案。
func actionLabelCN(a RoomAction) string {
	if a == ActionJoin {
		return "加入房间"
	}
	return "创建房间"
}

// promptRoomNameCreate 创建房间时询问可选的自定义房间名，返回规范化结果（空=随机）。
func promptRoomNameCreate(current string) string {
	if current != "" {
		code, err := resolveCreateRoom(current)
		if err != nil {
			log.Fatalf(red("房间名「%s」不合法：%v"), current, err)
		}
		return code
	}
	for {
		printStep(4, 4, "自定义房间名（可选）", "最多 6 个字符，支持中/英/数字；直接回车 = 随机生成 6 位房间码")
		fmt.Printf("%s ", cyan(">"))
		code, err := resolveCreateRoom(readLine(""))
		if err == nil {
			return code
		}
		fmt.Printf("%s %s\n", red("[错误]"), red(err.Error()))
	}
}

// promptRoomNameJoin 加入房间时询问必填的房间名，返回规范化结果。
func promptRoomNameJoin(current string) string {
	if current != "" {
		code, err := resolveJoinRoom(current)
		if err != nil {
			log.Fatalf(red("房间名「%s」不合法：%v"), current, err)
		}
		return code
	}
	for {
		printStep(4, 4, "房间名", "朋友发给你的房间名，1~6 个字符，支持中/英/数字（英文不区分大小写）")
		fmt.Printf("%s ", cyan(">"))
		code, err := resolveJoinRoom(readLine(""))
		if err == nil {
			return code
		}
		fmt.Printf("%s %s\n", red("[错误]"), red(err.Error()))
	}
}

func main() {
	flag.Parse()
	enableVT()
	log.SetFlags(log.Ltime)
	roomState.Store("paused")

	printHeader()

	myName = *nameFlag
	if myName == "" {
		printStep(1, 4, "你的昵称", "")
		myName = readLine("")
	}
	if myName == "" {
		myName = "观众"
	}
	filePath = *fileFlag
	if filePath == "" {
		printStep(2, 4, "视频文件完整路径", "把文件直接拖进这个窗口即可")
		filePath = readLine("")
	}
	if filePath == "" {
		log.Fatal(red("未指定视频文件"))
	}
	filePath = strings.Trim(filePath, `"' `)
	isLavfi := strings.HasPrefix(filePath, "av://")
	if !isLavfi {
		if _, err := os.Stat(filePath); err != nil {
			log.Fatalf("找不到文件: %s", filePath)
		}
	}
	if normalizeVerifyMode(*verifyModeFlag) == "" {
		log.Fatalf(red("校验模式只能是 strict 或 lenient（-verify=%q）"), *verifyModeFlag)
	}
	promptRoom()
	if *passFlag == "" {
		printStep(5, 5, "房间密码", "房间没设密码就直接回车")
		*passFlag = readLine("")
	}
	fmt.Println()

	// Issue #18：连接前计算本地片源 Quick Hash（只采样 3×64KiB，几十毫秒完成）。
	computeLocalQuickHash()

	// 1. 启动 mpv（暂停待命，等 hello 同步）
	mpvPath := findMpv()
	log.Printf("启动 mpv: %s", mpvPath)
	mpvCmd := exec.Command(mpvPath,
		"--input-ipc-server="+PIPE_NAME,
		"--force-window=yes",
		"--title=一起看-"+filepath.Base(filePath),
		"--pause",
		filePath)
	mpvCmd.Stdout = nil
	mpvCmd.Stderr = nil
	if err := mpvCmd.Start(); err != nil {
		log.Fatalf("无法启动 mpv（%s）: %v。请安装 mpv 或用 -mpv 指定路径。", mpvPath, err)
	}

	// 2. 等待命名管道就绪
	var merr error
	for i := 0; i < 30; i++ {
		time.Sleep(300 * time.Millisecond)
		mpv, merr = dialMpv(PIPE_NAME)
		if merr == nil {
			break
		}
	}
	if merr != nil {
		log.Fatalf("连接 mpv IPC 失败: %v", merr)
	}
	mpv.cmd("observe_property", 1, "pause")
	mpv.cmd("observe_property", 2, "paused-for-cache")
	mpv.cmd("observe_property", 3, "speed")
	log.Println(green("[mpv]") + " 已接管播放器")

	// 3. 连接服务器
	log.Printf("%s %s", dim("[网络]"), serverURL())
	c, _, err := websocket.DefaultDialer.Dial(serverURL(), nil)
	if err != nil {
		log.Fatalf("连接服务器失败: %v", err)
	}
	wsMu.Lock()
	ws = c
	wsMu.Unlock()
	// joinRoom 内部已经调用 sendFileInfo，这里不再重复调用。
	joinRoom(c)

	go wsReadLoop()

	// 3.5 运行期 stdin 指令：switch <视频路径> 房内换片（Issue #16，不断开房间/语音）；
	// mode strict|lenient 切换片源校验模式（仅房主）。交互输入阶段已结束，此时 stdin 只由这个循环读取；管道/关闭时自动结束。
	printRuntimeCommandsHint()
	startStdinCommandLoop(os.Stdin)

	// 4. 心跳
	go func() {
		for {
			time.Sleep(HEARTBEAT_EVERY)
			pos, ok := posOrLast()
			if !ok {
				// 位置不可信时宁可不发，也不要发一个 0 让服务端判成"漂移"
				continue
			}
			rate := rateOrLast()
			paused := mpv.isPaused()
			sendMsg(Msg{Type: "heartbeat", Position: pos, Rate: rate})
			st := "paused"
			if !paused && !lastCachePause {
				st = "playing"
			}
			if cur, _ := lastMemberState.Load().(string); cur != st {
				lastMemberState.Store(st)
				sendMsg(Msg{Type: "memberState", State: st})
			}
		}
	}()

	// 5. Ctrl+C 优雅退出
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	printQuit()
	sendMsg(Msg{Type: "leave"})
	mpv.cmd("quit")
	time.Sleep(300 * time.Millisecond)
	os.Exit(0)
}
