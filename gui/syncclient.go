//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// 本文件是 WebSocket 同步客户端，协议与 windows/main.go、Android 端完全一致。
// 服务端不需要任何改动。
//
// 关键设计（都是 v0.3 / v0.4 踩过坑之后定下来的）：
//   - 只在收到 hello 之后才允许上报本地操作，否则播放器启动期的初始事件会污染房间；
//   - 本地状态与服务器最近告知的状态一致时不上报，避免 A→B→A 回声；
//   - 位置永远取自服务器锚点推算，不信任任何"取不到就返回 0"的默认值；
//   - 写操作必须串行（v0.5.1）：gorilla/websocket 对并发写是直接 panic 的，
//     心跳线程与用户操作同时发包会整个进程崩掉；
//   - 断线要自己接回来（v0.5.1）：没有重连时，一次抖动就变成"两个人都还在看，
//     但谁也收不到谁"，这正是用户报的"互相看不到对方"的另一半成因。

type MemberInfo struct {
	Name     string  `json:"name"`
	State    string  `json:"state"`
	File     string  `json:"file,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	// Issue #18 片源一致性：成员上报的片源大小 / Quick Hash、
	// 与房间参考片源的一致性（"ok" / "mismatch" / "pending"）以及是否当前房主。
	Size      int64  `json:"size,omitempty"`
	FileHash  string `json:"fileHash,omitempty"`
	FileMatch string `json:"fileMatch,omitempty"`
	IsHost    bool   `json:"isHost,omitempty"`
	Online    bool   `json:"online"`
	// Issue #16 房内换片：该成员最近一次对齐的房间片源世代（0 = 尚未上报；
	// 落后于房间 videoEpoch 时 fileMatch 为 "pending"，需要重新选片并 fileInfo）。
	VideoEpoch int `json:"videoEpoch,omitempty"`
}

// 片源校验模式（Issue #18），与服务端 server/main.go 的 VerifyMode* 常量一致。
const (
	VerifyModeStrict  = "strict"  // 严格校验：比对 Quick Hash
	VerifyModeLenient = "lenient" // 仅校验时长（±2s）
)

// 片源一致性（Issue #18）：成员 fileMatch 的三种取值。
const (
	FileMatchOK       = "ok"
	FileMatchMismatch = "mismatch"
	FileMatchPending  = "pending"
)

// 服务端机器可读错误码（Issue #18）。
const (
	CodeFileMismatch = "FILE_MISMATCH"
	CodeHostOnly     = "HOST_ONLY"
)

// normalizeVerifyMode 规范化校验模式：去空白转小写后只认 strict / lenient；
// 空串与服务端一致按 strict 处理；其它非法值返回 ok=false。
func normalizeVerifyMode(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return VerifyModeStrict, true
	}
	if s == VerifyModeStrict || s == VerifyModeLenient {
		return s, true
	}
	return "", false
}

// 进房意图（Issue #17），与 server/main.go 的 handleJoin 约定一致：
//   - "create" 创建房间：自定义房间名必须合法，已存在则 joinError；留空由服务器随机生成；
//   - "join"   加入已有房间：不存在则 joinError，绝不静默新建；
//   - ""       自动重连 / 旧客户端：不存在则新建、存在则加入（兼容语义）。
const (
	ActionCreate = "create"
	ActionJoin   = "join"
)

// invalidRoomCodeMsg 与 server/main.go、windows/main.go 的文案保持一致，
// 用户无论在哪个端看到规则都相同。
const invalidRoomCodeMsg = "房间名最多 6 个字符，仅支持中文、英文字母和数字"

// normalizeRoomCode 去掉首尾空白，并把 ASCII a-z 转成 A-Z（与服务端规则一致）。
// 汉字与数字保持不变；其它字符原样保留，交给 validateRoomCode 拒绝（报错时能告知用户）。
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
// 1~6 个 Unicode 字符（中文按 rune 计），仅允许汉字、A-Z 和 0-9。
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

type Msg struct {
	Type     string       `json:"type"`
	Room     string       `json:"room,omitempty"`
	Name     string       `json:"name,omitempty"`
	Password string       `json:"password,omitempty"`
	Action   string       `json:"action,omitempty"` // 仅 join 首包：create / join；重连为空
	Position float64      `json:"position,omitempty"`
	Rate     float64      `json:"rate,omitempty"`
	State    string       `json:"state,omitempty"`
	Operator string       `json:"operator,omitempty"`
	AnchorMs int64        `json:"anchorMs,omitempty"`
	Members  []MemberInfo `json:"members,omitempty"`
	Error    string       `json:"error,omitempty"`
	File     string       `json:"file,omitempty"`
	Size     int64        `json:"size,omitempty"`
	Duration float64      `json:"duration,omitempty"`
	Created  bool         `json:"created,omitempty"`

	// —— Issue #18：片源一致性 / 房主 / 校验模式 / 参考片源 ——
	// FileHash 成员上报的 Quick Hash（fileInfo / members 元素）。
	// VerifyMode 校验模式："strict"（默认）或 "lenient"；join 建房时可携带，roomConfig 修改。
	// Host 当前房主昵称；Ref* 房间参考片源；Code 机器可读错误码（FILE_MISMATCH / HOST_ONLY）。
	// Reason sync 的触发原因：空表示普通操作；"fileMismatch" 表示片源不一致触发的自动暂停/回弹。
	FileHash    string  `json:"fileHash,omitempty"`
	VerifyMode  string  `json:"verifyMode,omitempty"`
	Host        string  `json:"host,omitempty"`
	RefFile     string  `json:"refFile,omitempty"`
	RefSize     int64   `json:"refSize,omitempty"`
	RefDuration float64 `json:"refDuration,omitempty"`
	RefHash     string  `json:"refHash,omitempty"`
	Code        string  `json:"code,omitempty"`
	Reason      string  `json:"reason,omitempty"`

	// —— Issue #16 房内换片：片源世代 / 最近切换者 ——
	// VideoEpoch 房间片源世代（随 hello / members 下发；switchVideo 触发的 sync 也带它）。
	// RefSwitcher 最近一次设置/切换房间参考片源的成员昵称（随 hello / members 下发）。
	VideoEpoch  int    `json:"videoEpoch,omitempty"`
	RefSwitcher string `json:"refSwitcher,omitempty"`

	// v1.0 语音：服务端未配置 LIVEKIT_* 时这两个字段不会出现（omitempty），
	// 客户端只解析透传，绝不因为字段缺失改变房间语义。
	VoiceUrl   string `json:"voiceUrl,omitempty"`
	VoiceToken string `json:"voiceToken,omitempty"`
}

// SyncEvent 是同步层推给界面的结构化事件。
type SyncEvent struct {
	Kind string      // joined / state / members / notice / error / closed / reconnecting
	Data interface{} // 具体载荷，前端按 Kind 解读
}

type SyncClient struct {
	mu      sync.Mutex
	writeMu sync.Mutex // gorilla 不允许并发写，所有 WriteMessage 都过这把锁
	conn    *websocket.Conn
	server  string
	room    string
	name    string
	pass    string

	// joinAction 是本次进房意图（Issue #17）：只随**首次** join 发送。
	// 一旦 hello 成功过，自动重连一律发空 action（"room already exists" 绝不能把重连打死）。
	joinAction string

	// 服务器最近一次告知的权威状态
	roomState string
	anchorPos float64
	anchorMs  int64
	rate      float64
	members   []MemberInfo
	lastFile  string
	lastDur   float64
	lastSize  int64
	lastHash  string // Issue #18：最近一次上报的 Quick Hash（重连时随 fileInfo 重放）
	helloDone bool

	// Issue #18：最近一次 hello / members 下发的房间级校验信息（受 mu 保护）。
	// 重连 replays fileInfo 时无需重放 roomConfig：房间配置由服务端保存、随 hello 下发。
	verifyMode   string
	host         string
	refFile      string
	refSize      int64
	refDuration  float64
	refHash      string
	// Issue #16 房内换片：房间片源世代 / 最近切换者（受 mu 保护）。
	videoEpoch  int
	refSwitcher string
	closed      bool
	reconnecting bool
	retryCount   int

	// v1.0 语音：最近一次 hello 下发的 LiveKit 接入信息（受 mu 保护）。
	// 只做透传，不缓存不刷新不落盘 —— token 是 6h JWT，过期由同步层重连拿新的。
	voiceURL   string
	voiceToken string

	// 上一次上报过的成员状态，避免每 5 秒刷一遍
	lastMemberState string

	onEvent     func(SyncEvent)
	posProvider func() (float64, bool)
	stopHB      chan struct{}
	stopAll     chan struct{}
	closeOnce   sync.Once
}

func newSyncClient(onEvent func(SyncEvent), posProvider func() (float64, bool)) *SyncClient {
	return &SyncClient{
		onEvent:     onEvent,
		posProvider: posProvider,
		stopHB:      make(chan struct{}),
		stopAll:     make(chan struct{}),
	}
}

func (c *SyncClient) emit(kind string, data interface{}) {
	if c.onEvent != nil {
		c.onEvent(SyncEvent{Kind: kind, Data: data})
	}
}

// Connect 建立连接并发送 join。
//
// action（Issue #17）："create" / "join"，空表示沿用旧语义（不存在则新建）。
// room：创建房间时是自定义房间名（可为空 = 服务器随机生成），加入时是目标房间名。
// 首次连不上直接返回错误给界面（用户需要马上知道地址填错了），
// 连上之后的断线由 readLoop 里的 reconnect 负责。
func (c *SyncClient) Connect(server, room, name, password, action string) error {
	c.mu.Lock()
	c.server, c.name, c.pass = normalizeServer(server), name, password
	c.room = room
	c.joinAction = normalizeJoinAction(action)
	c.closed = false
	c.helloDone = false
	c.lastMemberState = ""
	c.mu.Unlock()

	if err := c.dialAndJoin(); err != nil {
		return err
	}
	go c.readLoop()
	go c.heartbeatLoop()
	return nil
}

// normalizeJoinAction 统一进房意图的取值：只认 create / join，其余一律视为自动（""）。
func normalizeJoinAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case ActionCreate:
		return ActionCreate
	case ActionJoin:
		return ActionJoin
	default:
		return ""
	}
}

// joinMsg 组装一条 join 消息：只有首次 join（hello 还没成功过）才携带 action。
// 自动重连必须发空 action —— 服务端对 action=create 且房间已存在时返回 joinError，
// 若重连还带着 "create"，网络抖一下就再也回不来了（Issue #17 的核心坑）。
func (c *SyncClient) joinMsg() Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	join := Msg{Type: "join", Room: c.room, Name: c.name, Password: c.pass}
	if !c.helloDone {
		join.Action = c.joinAction
	}
	return join
}

// dialAndJoin 建一条新连接并发出 join（首次连接与重连共用）。
func (c *SyncClient) dialAndJoin() error {
	c.mu.Lock()
	server := c.server
	c.mu.Unlock()

	url := fmt.Sprintf("ws://%s/ws", server)
	dialer := websocket.Dialer{HandshakeTimeout: 8 * time.Second}
	conn, _, err := dialer.Dial(url, nil)
	if err != nil {
		return fmt.Errorf("无法连接服务器 %s：%w", server, err)
	}

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	join := c.joinMsg()
	if err := c.send(join); err != nil {
		conn.Close()
		return err
	}
	logf("join 已发送 server=%s room=%q name=%s action=%q", server, join.Room, join.Name, join.Action)
	return nil
}

func (c *SyncClient) send(m Msg) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("未连接")
	}
	data, _ := json.Marshal(m)

	// gorilla/websocket 检测到并发写会 panic，心跳与用户操作必须排队
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, data)
}

func (c *SyncClient) readLoop() {
	for {
		c.mu.Lock()
		conn := c.conn
		closed := c.closed
		c.mu.Unlock()
		if conn == nil || closed {
			return
		}

		_, data, err := conn.ReadMessage()
		if err != nil {
			c.mu.Lock()
			closed = c.closed
			c.mu.Unlock()
			if closed {
				return
			}
			logf("与服务器断开: %v", err)
			// 先通知界面"正在重连"，再进入重连循环；重连成功就继续读这条新连接
			c.emit("closed", err.Error())
			if c.reconnect() {
				continue
			}
			c.emit("error", "与服务器的连接已断开，重连失败")
			return
		}

		var m Msg
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		c.handle(m)
	}
}

// reconnect 指数退避重连（1s→10s，最多 20 次，约两分半）。
//
// 房间在服务端是保留 15 分钟的，所以断线回来还是同一个房间、同一个进度；
// 用的房间码必须是 c.room（服务器在 hello 里回填的），绝不能拿用户输入框的值，
// 否则"重连＝新建一个空房间"，v0.3 踩过。
func (c *SyncClient) reconnect() bool {
	backoff := time.Second
	for i := 0; i < 20; i++ {
		select {
		case <-c.stopAll:
			return false
		case <-time.After(backoff):
		}
		if c.isClosed() {
			return false
		}
		c.mu.Lock()
		c.reconnecting = true
		c.retryCount = i + 1
		c.mu.Unlock()
		c.emit("reconnecting", i+1)

		if err := c.dialAndJoin(); err != nil {
			logf("重连第 %d 次失败: %v", i+1, err)
			if backoff < 10*time.Second {
				backoff *= 2
			}
			continue
		}
		logf("重连成功（第 %d 次）", i+1)
		c.mu.Lock()
		c.reconnecting = false
		c.mu.Unlock()
		return true
	}
	return false
}

func (c *SyncClient) handle(m Msg) {
	switch m.Type {
	case "hello":
		c.mu.Lock()
		first := !c.helloDone
		c.helloDone = true
		c.room = m.Room
		c.roomState = m.State
		c.anchorPos = m.Position
		c.anchorMs = m.AnchorMs
		c.rate = m.Rate
		if c.rate == 0 {
			c.rate = 1
		}
		c.members = m.Members
		c.retryCount = 0
		c.reconnecting = false
		// 语音接入信息随 hello 一起下发：有则记下，没有则清空（重连到无语音房间要能感知）
		c.voiceURL, c.voiceToken = m.VoiceUrl, m.VoiceToken
		// Issue #18：hello 也携带房主 / 校验模式 / 参考片源，记下来统一透传给界面层。
		c.applyRoomMetaLocked(m)
		rate := c.rate
		file, dur, size, hash := c.lastFile, c.lastDur, c.lastSize, c.lastHash
		voiceOn := c.voiceURL != "" && c.voiceToken != ""
		verifyMode, host := c.verifyMode, c.host
		refFile, refSize, refDur, refHash := c.refFile, c.refSize, c.refDuration, c.refHash
		videoEpoch, refSwitcher := c.videoEpoch, c.refSwitcher
		c.mu.Unlock()

		// token 内容绝不进日志，只记长度，够排障且不泄漏。
		logf("[voice] hello room=%s voice=%d tokenLen=%d", m.Room, boolToInt(voiceOn), len(m.VoiceToken))

		// 重连后要重新上报片源信息（含 Quick Hash），否则成员列表会丢时长且严格校验无法通过。
		if !first && file != "" {
			c.send(Msg{Type: "fileInfo", File: file, Size: size, Duration: dur, FileHash: hash})
		}
		c.emit("joined", map[string]interface{}{
			"room":        m.Room,
			"created":     m.Created,
			"state":       m.State,
			"position":    c.targetPos(m.State, m.Position, m.AnchorMs, rate),
			"rate":        rate,
			"members":     m.Members,
			"again":       !first, // 重连回来的 hello，界面不要再弹"已加入房间"
			"voiceUrl":    m.VoiceUrl,
			"voiceToken":  m.VoiceToken,
			"host":        host,
			"verifyMode":  verifyMode,
			"refFile":     refFile,
			"refSize":     refSize,
			"refDuration": refDur,
			"refHash":     refHash,
			"videoEpoch":  videoEpoch,
			"refSwitcher": refSwitcher,
		})

	case "sync":
		logf("recv sync state=%s pos=%.2f op=%s reason=%s", m.State, m.Position, m.Operator, m.Reason)
		c.mu.Lock()
		c.roomState = m.State
		c.anchorPos = m.Position
		c.anchorMs = m.AnchorMs
		if m.Rate > 0 {
			c.rate = m.Rate
		}
		pos := c.targetPos(m.State, m.Position, m.AnchorMs, c.rate)
		op := m.Operator
		state := m.State
		reason := m.Reason
		rate := c.rate
		// Issue #16：switchVideo 触发的 sync 携带新参考文件名与新世代；
		// 收到它意味着房间参考已经变了，本地缓存也要跟着更新。
		file := m.File
		epoch := m.VideoEpoch
		if epoch > 0 && epoch > c.videoEpoch {
			c.videoEpoch = epoch
		}
		if reason == "switchVideo" && file != "" {
			c.refFile = file
		}
		c.mu.Unlock()

		if reason == "" {
			reason = "sync" // 兼容旧字段语义：普通状态变更的 reason 仍是 "sync"
		}
		c.emit("state", map[string]interface{}{
			"state":      state,
			"position":   pos,
			"rate":       rate,
			"operator":   op,
			"reason":     reason,
			"file":       file,
			"videoEpoch": epoch,
		})

	case "forceSeek":
		logf("recv forceSeek pos=%.2f op=%s", m.Position, m.Operator)
		c.mu.Lock()
		c.anchorPos = m.Position
		c.anchorMs = time.Now().UnixMilli()
		state := c.roomState
		rate := c.rate
		c.mu.Unlock()
		c.emit("state", map[string]interface{}{
			"state":    state,
			"position": m.Position,
			"rate":     rate,
			"operator": m.Operator,
			"reason":   "forceSeek",
		})

	case "members":
		c.mu.Lock()
		c.members = m.Members
		c.applyRoomMetaLocked(m)
		verifyMode, host := c.verifyMode, c.host
		refFile, refSize, refDur, refHash := c.refFile, c.refSize, c.refDuration, c.refHash
		videoEpoch, refSwitcher := c.videoEpoch, c.refSwitcher
		c.mu.Unlock()
		// Issue #18：members 同时携带房间级房主 / 校验模式 / 参考片源。
		// Issue #16：还携带片源世代 videoEpoch 与最近切换者 refSwitcher。
		// 载荷保持 map（members / host / verifyMode / ref* / videoEpoch / refSwitcher），前端按字段读取。
		c.emit("members", map[string]interface{}{
			"members":     m.Members,
			"host":        host,
			"verifyMode":  verifyMode,
			"refFile":     refFile,
			"refSize":     refSize,
			"refDuration": refDur,
			"refHash":     refHash,
			"videoEpoch":  videoEpoch,
			"refSwitcher": refSwitcher,
		})

	case "join":
		c.emit("notice", m.Name+" 加入了房间")

	case "leave":
		c.emit("notice", m.Name+" 离开了房间")

	case "joinError":
		c.handleJoinError(m.Error)

	case "error":
		logf("recv error code=%q msg=%q", m.Code, m.Error)
		c.emit("error", map[string]interface{}{
			"message": m.Error,
			"code":    m.Code,
		})
	}
}

// applyRoomMetaLocked 把 hello / members 携带的房间级校验信息写入客户端缓存（需持有 c.mu）。
// verifyMode 为空时与服务器一致按 strict 处理；其余字段空值表示"服务器没有给"。
func (c *SyncClient) applyRoomMetaLocked(m Msg) {
	if mode, ok := normalizeVerifyMode(m.VerifyMode); ok {
		c.verifyMode = mode
	} else {
		c.verifyMode = VerifyModeStrict
	}
	c.host = m.Host
	c.refFile = m.RefFile
	c.refSize = m.RefSize
	c.refDuration = m.RefDuration
	c.refHash = m.RefHash
	// Issue #16：片源世代 / 最近切换者（旧服务器不下发时保持零值）。
	c.videoEpoch = m.VideoEpoch
	c.refSwitcher = m.RefSwitcher
}

// handleJoinError 处理服务端显式拒绝进房（Issue #17）：
// 房间已存在 / 房间不存在 / 房间名非法 / 密码错误 / 昵称被占用 都走这里。
//
// 首次进房被拒：连接已失效，标 closed 并把服务端原文透传给界面（joinAttempt 失败）。
// 重连被拒：最常撞到的是"昵称被自己那条还没超时的旧连接占着"，服务端 60 秒
// 读超时后会自己清掉；即使不是，下一轮重连也会再试一次，等下一轮即可，
// 因此这里只记日志、不把界面打成"已断开"。
func (c *SyncClient) handleJoinError(msg string) {
	if strings.TrimSpace(msg) == "" {
		msg = "加入房间失败，请稍后重试"
	}
	c.mu.Lock()
	retrying := c.reconnecting
	if !retrying {
		c.closed = true
	}
	c.mu.Unlock()
	if retrying {
		logf("重连被拒绝: %s（稍后重试）", msg)
		return
	}
	logf("进房被拒绝: %s", msg)
	c.emit("joinError", msg)
}

// targetPos 用服务器锚点推算当前播放位置。
func (c *SyncClient) targetPos(state string, pos float64, anchorMs int64, rate float64) float64 {
	if state != "playing" {
		return pos
	}
	if anchorMs <= 0 {
		return pos
	}
	delta := float64(time.Now().UnixMilli()-anchorMs) / 1000 * rate
	if delta < 0 {
		delta = 0
	}
	return pos + delta
}

// RoomState 返回服务器最近告知的播放状态。
func (c *SyncClient) RoomState() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.roomState
}

func (c *SyncClient) Room() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.room
}

func (c *SyncClient) Members() []MemberInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.members
}

// RoomVerifyMeta 返回最近一次 hello / members 下发的房间级校验信息
// （Issue #18：房主、校验模式、参考片源）。未进房或旧版服务器时为空值。
func (c *SyncClient) RoomVerifyMeta() (host, verifyMode, refFile string, refSize int64, refDuration float64, refHash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.host, c.verifyMode, c.refFile, c.refSize, c.refDuration, c.refHash
}

// RoomVideoMeta 返回最近一次 hello / members 下发的片源世代与最近切换者（Issue #16）。
// 未进房或旧版服务器时为 0 / ""。
func (c *SyncClient) RoomVideoMeta() (videoEpoch int, refSwitcher string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.videoEpoch, c.refSwitcher
}

// VoiceConfig 返回最近一次 hello 下发的语音接入信息（未配置语音时两者皆为空串）。
// 语音层迟挂载时用它取当前值，避免"错过事件就永久无语音"。
func (c *SyncClient) VoiceConfig() (url, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.voiceURL, c.voiceToken
}

// boolToInt 只用于日志里的 voice=1/0。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (c *SyncClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// ---------- 本地操作上报 ----------

// ReportPlay 上报"我开始播放了"。位置与状态都与房间一致时不重复发送。
func (c *SyncClient) ReportPlay(pos, rate float64) {
	c.mu.Lock()
	if !c.helloDone || c.roomState == "playing" {
		c.mu.Unlock()
		return
	}
	c.roomState = "playing"
	c.anchorPos, c.anchorMs, c.rate = pos, time.Now().UnixMilli(), rate
	c.mu.Unlock()
	logf("send play pos=%.2f rate=%.2f", pos, rate)
	c.send(Msg{Type: "play", Position: pos, Rate: rate})
	c.ReportMemberState("playing")
}

func (c *SyncClient) ReportPause(pos float64) {
	c.mu.Lock()
	if !c.helloDone || c.roomState == "paused" {
		c.mu.Unlock()
		return
	}
	c.roomState = "paused"
	c.anchorPos, c.anchorMs = pos, time.Now().UnixMilli()
	c.mu.Unlock()
	logf("send pause pos=%.2f", pos)
	c.send(Msg{Type: "pause", Position: pos})
	c.ReportMemberState("paused")
}

func (c *SyncClient) ReportSeek(pos float64) {
	c.mu.Lock()
	if !c.helloDone {
		c.mu.Unlock()
		return
	}
	c.anchorPos, c.anchorMs = pos, time.Now().UnixMilli()
	c.mu.Unlock()
	logf("send seek pos=%.2f", pos)
	c.send(Msg{Type: "seek", Position: pos})
}

// ReportMemberState 上报自己的播放器状态（有变化才发）。
// 不这么做的话，成员面板里的"谁在播放"要等到下一次心跳才更新。
func (c *SyncClient) ReportMemberState(state string) {
	switch state {
	case "playing", "paused", "buffering":
	default:
		return
	}
	c.mu.Lock()
	if !c.helloDone || c.lastMemberState == state {
		c.mu.Unlock()
		return
	}
	c.lastMemberState = state
	c.mu.Unlock()
	c.send(Msg{Type: "memberState", State: state})
}

// SetFileInfo 只缓存并发送完整有效的片源信息（Issue #18 起含 Quick Hash）。
// duration=0 通常只表示 mpv 尚未完成解析，不能覆盖已知时长，也不能让上层
// 把 fileSent 标成 true。fileHash 非法/为空时仍发送 fileInfo（仅不带哈希），
// 严格模式下服务端会把该成员判为 mismatch，所以 LoadVideo 会先把哈希算好。
// 缓存 fileName/size/dur/hash 供重连时原样重放。返回是否已实际写入当前 WebSocket。
func (c *SyncClient) SetFileInfo(name string, size int64, dur float64, fileHash string) bool {
	if name == "" || dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
		return false
	}
	hash := normalizeFileHash(fileHash) // 去空白转小写，非法值置空（等价于未上报）
	c.mu.Lock()
	c.lastFile, c.lastDur, c.lastSize, c.lastHash = name, dur, size, hash
	c.mu.Unlock()
	if err := c.send(Msg{Type: "fileInfo", File: name, Size: size, Duration: dur, FileHash: hash}); err != nil {
		logf("fileInfo 发送失败: %v", err)
		return false
	}
	return true
}

// SwitchVideo 发送房内换片（Issue #16）：{"type":"switchVideo","file":..,"size":..,"duration":..,"fileHash":..}。
// 服务端据此 videoEpoch++、把房间参考换成发起者的新片源（refSwitcher=发起者）、房间重置
// paused@0，并向其他在线成员广播 sync{reason:"switchVideo"} + members（他们变 pending）。
// 服务端要求至少 file / 合法 fileHash / duration>0 三者之一（hasValidSwitchFile），
// 这里只在三者全缺时本地直接返回错误，避免打扰服务器。
// duration=0（mpv 还没读出时长）时仍会发送，随后由调用方在 duration 事件到达后补发
// fileInfo 更新 refDuration（见 docs §13.3 发起者后续补报）。
// 与 SetFileInfo 一样缓存 lastFile/lastSize/lastDur/lastHash 供重连重放。
func (c *SyncClient) SwitchVideo(name string, size int64, dur float64, fileHash string) error {
	hash := normalizeFileHash(fileHash) // 去空白转小写，非法值置空（等价于未上报）
	validDur := dur > 0 && !math.IsNaN(dur) && !math.IsInf(dur, 0)
	if strings.TrimSpace(name) == "" && hash == "" && !validDur {
		return fmt.Errorf("switchVideo 需要有效的片源信息（file/fileHash/duration）")
	}
	if !validDur {
		dur = 0
	}
	c.mu.Lock()
	c.lastFile, c.lastDur, c.lastSize, c.lastHash = name, dur, size, hash
	c.mu.Unlock()
	if err := c.send(Msg{Type: "switchVideo", File: name, Size: size, Duration: dur, FileHash: hash}); err != nil {
		logf("switchVideo 发送失败: %v", err)
		return err
	}
	logf("send switchVideo file=%q size=%d dur=%.1f hash=%s", name, size, dur, hash)
	return nil
}

// SendRoomConfig 发送房间级配置（Issue #18：仅房主可修改校验模式）。
// verifyMode 只接受 "strict" / "lenient"（大小写/空白容错），其它值本地直接拒绝，
// 不打扰服务器。成功写入 WebSocket 返回 nil；未连接或写入失败返回错误。
func (c *SyncClient) SendRoomConfig(verifyMode string) error {
	mode, ok := normalizeVerifyMode(verifyMode)
	if !ok || strings.TrimSpace(verifyMode) == "" {
		// 与服务器一致：空串按 strict，但 roomConfig 必须显式给出合法值。
		return fmt.Errorf("校验模式只能是 strict 或 lenient")
	}
	if err := c.send(Msg{Type: "roomConfig", VerifyMode: mode}); err != nil {
		return err
	}
	logf("send roomConfig verifyMode=%s", mode)
	return nil
}

func (c *SyncClient) SetRate(rate float64) {
	c.mu.Lock()
	c.rate = rate
	pos := c.anchorPos
	state := c.roomState
	c.mu.Unlock()
	if state == "playing" {
		c.send(Msg{Type: "play", Position: pos, Rate: rate})
	}
	// 暂停时调速，服务器不会收到任何消息（play 会顺带把房间改成 playing），
	// 所以只把倍速记在本地，等真正播放时随 play 一起带上。
}

// ---------- 心跳 / 断线重连 ----------

func (c *SyncClient) heartbeatLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.stopHB:
			return
		case <-t.C:
			c.mu.Lock()
			done := c.helloDone
			rate := c.rate
			c.mu.Unlock()
			if !done {
				continue
			}
			var pos float64
			var ok bool
			if c.posProvider != nil {
				pos, ok = c.posProvider()
			}
			if !ok {
				continue // 取不到位置就不发，绝不用 0 冒充
			}
			if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				rate = 1.0
			}
			c.send(Msg{Type: "heartbeat", Position: pos, Rate: rate})
		}
	}
}

// Close 主动断开（离开房间）。
func (c *SyncClient) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()

	c.closeOnce.Do(func() { close(c.stopAll) })
	select {
	case <-c.stopHB:
	default:
		close(c.stopHB)
	}
	if conn != nil {
		c.writeMu.Lock()
		conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"leave"}`))
		c.writeMu.Unlock()
		conn.Close()
	}
}
