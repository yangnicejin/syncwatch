// syncwatch-server: 「一起看」同步观影信令服务器
//
// 只负责房间管理与播放指令转发，不接触任何视频数据。
// 协议文档：docs/02-同步协议.md
// 部署说明：docs/03-服务端部署.md
package main

import (
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	MAX_MEMBERS   = 5 // 房间人数上限
	SEEK_DEBOUNCE = 120 * time.Millisecond
	DRIFT_SOFT    = 0.3 // 秒：忽略
	DRIFT_HARD    = 1.0 // 秒：强制纠偏
	// 空房保留时长。原来最后一个成员一离开就删房，断线重连必然回到 0 秒。
	EMPTY_ROOM_TTL  = 15 * time.Minute
	HEARTBEAT_LATE  = 30 * time.Second // 心跳超时踢出
	PING_PERIOD     = 20 * time.Second
	PONG_TIMEOUT    = 60 * time.Second
	RATE_LIMIT      = 40            // 每秒每连接最大消息数(粗略)
	ROOM_IDLE_TTL   = 2 * time.Hour // 空房间保留时长
	VOICE_TOKEN_TTL = 6 * time.Hour // 语音 token 有效期
	// 同名接管阈值：成员超过该时长没有心跳，视为旧连接已死，
	// 允许新连接接管同名身份。取 3 个心跳周期，避免网络抖动误踢活人。
	TAKEOVER_STALE = 15 * time.Second

	// QuickHashChunkSize 片源 Quick Hash 分块大小（64 KiB）。
	// 算法见 docs/02-同步协议.md「Quick Hash」一节：
	//   size <= 3*65536：SHA-256(整个文件 + uint64_be(size))
	//   size >  3*65536：SHA-256(head 64KiB + mid 64KiB + tail 64KiB + uint64_be(size))
	QuickHashChunkSize = 65536
	// VerifyModeStrict 严格校验：必须比对 fileHash。
	VerifyModeStrict = "strict"
	// VerifyModeLenient 宽松校验：仅比对时长（±2s）。
	VerifyModeLenient = "lenient"
	// DurationToleranceSeconds 时长校验容差（秒），strict 的旧房间兜底与 lenient 共用。
	DurationToleranceSeconds = 2.0
	// 机器可读错误码。
	CodeFileMismatch = "FILE_MISMATCH"
	CodeHostOnly     = "HOST_ONLY"
)

// ---------- 消息 ----------

type Msg struct {
	Type string `json:"type"`
	Room string `json:"room,omitempty"`
	// Action 仅用于 join：
	//   "create" 创建房间（房间已存在则报错，room 为空时服务器随机生成 6 位房间码）
	//   "join"   加入已存在的房间（房间不存在则报错）
	//   ""       旧客户端 / 自动重连：保持 getOrCreateRoom 语义（不存在则新建）
	Action   string  `json:"action,omitempty"`
	Password string  `json:"password,omitempty"`
	Name     string  `json:"name,omitempty"`
	Position float64 `json:"position,omitempty"`
	Rate     float64 `json:"rate,omitempty"`
	State    string  `json:"state,omitempty"` // playing/paused/buffering (memberState)
	Operator string  `json:"operator,omitempty"`
	AnchorMs int64   `json:"anchorMs,omitempty"`
	Error    string  `json:"error,omitempty"`
	File     string  `json:"file,omitempty"`
	Size     int64   `json:"size,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	// FileHash 是片源 Quick Hash（64 位小写十六进制，算法见 docs/02-同步协议.md）。
	FileHash string `json:"fileHash,omitempty"`
	// VerifyMode 片源校验模式："strict"（默认，比对 fileHash）或 "lenient"（仅比对时长 ±2s）。
	// 仅在 join（建房时）与 roomConfig 中使用。
	VerifyMode string `json:"verifyMode,omitempty"`
	// Host 当前房主昵称；随 hello / members 下发。
	Host string `json:"host,omitempty"`
	// 房间参考片源（房主首次上报的片源），随 hello / members 下发。
	RefFile     string  `json:"refFile,omitempty"`
	RefSize     int64   `json:"refSize,omitempty"`
	RefDuration float64 `json:"refDuration,omitempty"`
	RefHash     string  `json:"refHash,omitempty"`
	// VideoEpoch 房间片源世代（Issue #16）：每次 switchVideo 递增，随 hello / members 下发；
	// 也用于 switchVideo 触发的 sync 广播，客户端据此知道"换片后要重新选片"。
	// 成员的 videoEpoch 落后于房间 → fileMatch="pending"（未为新片源选片/校验）。
	VideoEpoch int `json:"videoEpoch,omitempty"`
	// RefSwitcher 最近一次设置/切换房间参考片源的成员昵称（Issue #16），随 hello / members 下发。
	RefSwitcher string `json:"refSwitcher,omitempty"`
	// Code 机器可读的错误码（如 "FILE_MISMATCH"、"HOST_ONLY"）。
	Code    string       `json:"code,omitempty"`
	Members []MemberInfo `json:"members,omitempty"`
	Reason  string       `json:"reason,omitempty"`
	// Created 仅在 hello 中出现：true 表示本次 join 新建了房间，
	// false 表示加入了一个已存在的房间。客户端用它提示用户
	// “你输入的房间码不存在，已为你新建房间”，避免误以为进了朋友的房间。
	Created bool `json:"created,omitempty"`
	// VoiceUrl / VoiceToken 仅在配置了完整 LiveKit 凭据时随 hello 下发。
	// token 是 bearer 凭证，禁止写入日志。
	VoiceUrl   string `json:"voiceUrl,omitempty"`
	VoiceToken string `json:"voiceToken,omitempty"`
}

type MemberInfo struct {
	Name     string  `json:"name"`
	State    string  `json:"state"` // playing/paused/buffering
	File     string  `json:"file,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Size     int64   `json:"size,omitempty"`
	FileHash string  `json:"fileHash,omitempty"`
	// FileMatch 片源一致性："ok" / "mismatch" / "pending"（见 computeFileMatchLocked）。
	FileMatch string `json:"fileMatch,omitempty"`
	// VideoEpoch 该成员最近一次对齐（fileInfo / switchVideo）的房间片源世代。
	// 0 表示尚未上报；落后于房间 videoEpoch 时为"待选新片"。
	VideoEpoch int  `json:"videoEpoch,omitempty"`
	IsHost     bool `json:"isHost,omitempty"`
	Online     bool `json:"online"`
}

// ---------- 语音 token ----------

type voiceConfig struct {
	url    string
	key    string
	secret string
}

type voiceGrant struct {
	Room              string   `json:"room"`
	RoomJoin          bool     `json:"roomJoin"`
	CanPublish        bool     `json:"canPublish"`
	CanPublishSources []string `json:"canPublishSources"`
	CanSubscribe      bool     `json:"canSubscribe"`
	CanPublishData    bool     `json:"canPublishData"`
	RoomAdmin         bool     `json:"roomAdmin"`
	RoomCreate        bool     `json:"roomCreate"`
	RoomRecord        bool     `json:"roomRecord"`
	Recorder          bool     `json:"recorder"`
}

type voiceClaims struct {
	Iss   string     `json:"iss"`
	Sub   string     `json:"sub"`
	Name  string     `json:"name"`
	Nbf   int64      `json:"nbf"`
	Exp   int64      `json:"exp"`
	Video voiceGrant `json:"video"`
}

var voiceCfg voiceConfig

func loadVoiceConfig() voiceConfig {
	return voiceConfig{
		url:    os.Getenv("LIVEKIT_URL"),
		key:    os.Getenv("LIVEKIT_API_KEY"),
		secret: os.Getenv("LIVEKIT_API_SECRET"),
	}
}

func (c voiceConfig) ready() bool {
	parsedURL, err := url.Parse(c.url)
	return strings.TrimSpace(c.url) != "" && strings.TrimSpace(c.key) != "" && strings.TrimSpace(c.secret) != "" &&
		err == nil && (parsedURL.Scheme == "ws" || parsedURL.Scheme == "wss") && parsedURL.Host != ""
}

// token 生成 LiveKit HS256 JWT；只授予加入指定房间、发布麦克风与订阅的权限。
func (c voiceConfig) token(room, name string) (string, error) {
	var suffix [2]byte
	if _, err := crand.Read(suffix[:]); err != nil {
		return "", err
	}
	now := time.Now()
	claims := voiceClaims{
		Iss:  c.key,
		Sub:  name + "#" + hex.EncodeToString(suffix[:]),
		Name: name,
		Nbf:  now.Unix(),
		Exp:  now.Add(VOICE_TOKEN_TTL).Unix(),
		Video: voiceGrant{
			Room:              room,
			RoomJoin:          true,
			CanPublish:        true,
			CanPublishSources: []string{"microphone"},
			CanSubscribe:      true,
			CanPublishData:    false,
		},
	}
	header, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// ---------- 房间与成员 ----------

type Member struct {
	conn     *websocket.Conn
	send     chan []byte
	done     chan struct{}
	writeMu  sync.Mutex // 文本、ping 与关闭前错误帧共用，禁止并发写 WebSocket
	name     string
	room     *Room
	file     string
	size     int64
	duration float64
	fileHash string
	// videoEpoch 成员已对齐的房间片源世代（Issue #16）：0 直到上报 fileInfo 或发起 switchVideo；
	// 房间换片后其他成员的 videoEpoch 落后于房间，computeFileMatchLocked 返回 "pending"。
	videoEpoch int
	// joinedSeq 单调递增的入房序号：房主离开时据此把房主转给最早入房的在线成员。
	joinedSeq int64
	state     string // playing/paused/buffering
	lastHB    time.Time
	lastPos   float64
	rate      float64 // 最近一次心跳时的本地倍速
	quota     int     // 简单限流
	quotaAt   time.Time
	closed    sync.Once
	// superseded 表示该成员已被同名的新连接接管。
	// 接管时旧连接不再广播 leave/members，避免把新成员一起“送走”。
	superseded bool
	// 上一次心跳是否已经超阈值。连续两次才纠偏，单次抖动不折腾用户。
	driftWarned bool
}

type Room struct {
	mu       sync.Mutex
	code     string
	password string
	state    string  // playing / paused
	position float64 // anchor 时刻的进度(秒)
	anchor   time.Time
	rate     float64
	members  map[*Member]bool
	created  time.Time

	// host 房主昵称（创建者；房主离开/断线时转给最早入房的在线成员）。
	host string
	// verifyMode 片源校验模式："strict"（默认）/ "lenient"，仅房主可通过 roomConfig 修改。
	verifyMode string
	// 房间参考片源（房主上报的片源），其他成员据此计算 fileMatch。
	refFile     string
	refSize     int64
	refDuration float64
	refHash     string
	// refSwitcher 最近一次设置/切换参考片源的成员昵称（Issue #16）。
	refSwitcher string
	// videoEpoch 片源世代（Issue #16）：newRoom 初始化为 1，每次 switchVideo 递增。
	// 成员 videoEpoch < r.videoEpoch → "pending"，需要重新选片并上报 fileInfo。
	videoEpoch int

	// seek 使用真正的尾沿防抖：每次 seek 都替换定时任务，并记录最后操作者。
	// seekSeq 让已经来不及 Stop 的旧回调失效，避免旧定时器广播新状态。
	seekTimer    *time.Timer
	seekSeq      uint64
	seekOperator *Member
	// 房间变空的时刻。空房不立即销毁——手机切后台、WiFi 抖动都会短暂断开，
	// 立刻删房会让重连的客户端拿到一个全新房间（进度 0），表现为"跳回片头"。
	emptySince time.Time
}

var (
	hubMu     sync.Mutex
	rooms     = map[string]*Room{}
	joinSeqMu sync.Mutex
	joinSeq   int64 // 全局单调递增的入房序号（在 hubMu 内递增）
)

// sanitizePos 过滤明显异常的位置：NaN / Inf / 负数 / 超过 24 小时。
// 这是"跳回片头"的最后一道防线——即使某个客户端报错，也不会污染房间状态。
func sanitizePos(p float64) (float64, bool) {
	if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 24*3600 {
		return 0, false
	}
	return p, true
}

// 当前权威进度
func (r *Room) currentPos() float64 {
	if r.state == "playing" {
		return r.position + time.Since(r.anchor).Seconds()*r.rate
	}
	return r.position
}

func (r *Room) snapshot() (state string, pos float64, anchorMs int64, rate float64) {
	pos = r.currentPos()
	if r.state == "playing" {
		// 以当前时刻为新锚点返回，客户端计算简单
		r.position, r.anchor = pos, time.Now()
	}
	return r.state, r.position, r.anchor.UnixMilli(), r.rate
}

func (r *Room) memberInfos() []MemberInfo {
	infos := make([]MemberInfo, 0, len(r.members))
	for m := range r.members {
		infos = append(infos, MemberInfo{
			Name:       m.name,
			State:      m.state,
			File:       m.file,
			Duration:   m.duration,
			Size:       m.size,
			FileHash:   m.fileHash,
			FileMatch:  computeFileMatchLocked(r, m),
			VideoEpoch: m.videoEpoch,
			IsHost:     m.name == r.host && r.host != "",
			Online:     true,
		})
	}
	return infos
}

// ---------- Quick Hash（Issue #18） ----------

// computeQuickHash 按统一算法计算片源 Quick Hash，返回 64 位小写十六进制。
// 算法（客户端与服务端必须一致，详见 docs/02-同步协议.md）：
//   - size <= 3*QuickHashChunkSize(196608)：SHA-256(整个文件 [0,size) + uint64_be(size))
//   - size >  3*QuickHashChunkSize：SHA-256(head[0,64KiB) + mid[(size-64KiB)/2, +64KiB) + tail[size-64KiB,size) + uint64_be(size))
//
// 仅用 3×64KiB 采样即可在几十毫秒内区分不同片源，避免整文件哈希阻塞客户端。
func computeQuickHash(data []byte) string {
	size := int64(len(data))
	const chunk = QuickHashChunkSize
	h := sha256.New()
	if size <= 3*chunk {
		h.Write(data)
	} else {
		mid := (size - chunk) / 2
		h.Write(data[0:chunk])
		h.Write(data[mid : mid+chunk])
		h.Write(data[size-chunk : size])
	}
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(size))
	h.Write(sz[:])
	return hex.EncodeToString(h.Sum(nil))
}

// normalizeFileHash 规范化客户端上报的 fileHash：去空白、转小写；
// 仅接受 64 位十六进制（摘要格式），否则返回空串（视为未上报，不参与严格校验）。
func normalizeFileHash(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

// ---------- 片源一致性（Issue #18） ----------

// computeFileMatchLocked 计算成员片源与房间参考片源的一致性（需持有 room.mu）：
//   - 房间无参考片源 → "pending"
//   - 成员未上报片源 → "pending"
//   - lenient：仅比对时长，|m.duration - refDuration| <= 2.0s → "ok"，否则 "mismatch"；
//     任一侧时长未知 → "pending"
//   - strict（默认）：参考有 fileHash 时必须比对哈希（成员缺少哈希 → "mismatch"）；
//     旧房间无 refHash 时退回时长比对（±2s）；
//   - Issue #16：房间换片（videoEpoch > 1）后，尚未为新片源选片/上报的成员
//     （m.videoEpoch < r.videoEpoch）一律 "pending"，直到其发送 fileInfo 对齐新世代。
func computeFileMatchLocked(r *Room, m *Member) string {
	if !roomHasRef(r) {
		return "pending"
	}
	if r.videoEpoch > 1 && m.videoEpoch < r.videoEpoch {
		return "pending"
	}
	if m.fileHash == "" && m.duration <= 0 && m.file == "" {
		return "pending"
	}
	if r.verifyMode == VerifyModeLenient {
		return matchByDuration(r.refDuration, m.duration)
	}
	if r.refHash != "" {
		if m.fileHash != "" {
			if strings.EqualFold(m.fileHash, r.refHash) {
				return "ok"
			}
			return "mismatch"
		}
		// 严格模式：参考有哈希而成员没有哈希，无法证明一致 → 视为不一致。
		return "mismatch"
	}
	// 旧房间（参考只有时长/文件名，没有哈希）：退回时长比对。
	return matchByDuration(r.refDuration, m.duration)
}

// matchByDuration 时长比对：任一侧未知 → pending；|a-b| <= 2s → ok；否则 mismatch。
func matchByDuration(ref, got float64) string {
	if ref <= 0 || got <= 0 {
		return "pending"
	}
	if math.Abs(got-ref) <= DurationToleranceSeconds {
		return "ok"
	}
	return "mismatch"
}

// roomHasRef 房间是否已建立参考片源。
func roomHasRef(r *Room) bool {
	return r.refHash != "" || r.refDuration > 0 || r.refFile != ""
}

// roomHasFileInfo 成员是否上报了任何有效片源信息。
func (m *Member) hasFileInfo() bool {
	return m.file != "" || m.fileHash != "" || m.duration > 0
}

// refReadyForPlay 房间参考片源是否足以在 play 时做全员校验。
// 兼容旧测试/旧客户端：房间只有成员自报 file/duration 而没有任何哈希、也没有时长时不拦截。
func refReadyForPlay(r *Room) bool {
	return roomHasRef(r) && (r.refHash != "" || r.refDuration > 0)
}

// nextJoinSeqLocked 分配全局单调递增的入房序号，用于房主转移时判定"最早入房"。
func nextJoinSeqLocked() int64 {
	joinSeqMu.Lock()
	defer joinSeqMu.Unlock()
	joinSeq++
	return joinSeq
}

// normalizeVerifyMode 规范化校验模式：空 → "strict"；"strict"/"lenient" 原样；其它非法值返回 ok=false。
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

// verifyModeLabel 给用户看的模式名称。
func verifyModeLabel(mode string) string {
	if mode == VerifyModeLenient {
		return "仅校验时长"
	}
	return "严格校验"
}

// sendMsg 向单个成员投递一条消息（需持有 room.mu，非阻塞）。
func (m *Member) sendMsg(msg Msg) {
	data, _ := json.Marshal(msg)
	select {
	case m.send <- data:
	default:
		go m.close("send buffer full")
	}
}

// sendCodeError 向成员发送带机器可读 code 的错误消息。
func (m *Member) sendCodeError(code, text string) {
	m.sendMsg(Msg{Type: "error", Error: text, Code: code})
}

// mismatchedMembersLocked 收集所有在线成员中文件校验结果不是 "ok" 的成员（需持有 room.mu）。
func (r *Room) mismatchedMembersLocked() []*Member {
	var bad []*Member
	for mem := range r.members {
		if computeFileMatchLocked(r, mem) != "ok" {
			bad = append(bad, mem)
		}
	}
	return bad
}

// autoPauseLocked 房间处于 playing 且存在文件不一致成员时自动暂停：
// 定格当前权威进度、取消待发 seek，广播 sync(reason=fileMismatch)，
// 给不一致成员发错误（其他人仅收到 sync）。
// 返回 true 表示发生了自动暂停（需持有 room.mu）。
func (r *Room) autoPauseLocked(operator string) bool {
	if r.state != "playing" {
		return false
	}
	bad := r.mismatchedMembersLocked()
	if len(bad) == 0 {
		return false
	}
	r.resetPositionLocked()
	r.broadcast(nil, Msg{
		Type: "sync", State: "paused", Position: r.position, AnchorMs: r.anchor.UnixMilli(),
		Rate: r.rate, Reason: "fileMismatch", Operator: operator,
	})
	msg := mismatchMessage(r, bad)
	for _, mem := range bad {
		mem.sendCodeError(CodeFileMismatch, msg)
	}
	log.Printf("[room %s] 自动暂停：%s（操作者 %s）", r.code, mismatchSummary(r, bad), operator)
	return true
}

// mismatchSummary 生成"昵称(原因)"列表，例如 "小红(不一致)、小明(待校验)"。
func mismatchSummary(r *Room, bad []*Member) string {
	parts := make([]string, 0, len(bad))
	for _, mem := range bad {
		reason := "不一致"
		if computeFileMatchLocked(r, mem) == "pending" {
			reason = "待校验"
		}
		parts = append(parts, mem.name+"("+reason+")")
	}
	return strings.Join(parts, "、")
}

// mismatchMessage 面向用户的一致性问题文案：点名不一致/待校验成员与当前校验模式。
func mismatchMessage(r *Room, bad []*Member) string {
	return "片源校验未通过，无法播放（当前模式：" + verifyModeLabel(r.verifyMode) + "）；" +
		"以下成员片源不一致或尚未上报：" + mismatchSummary(r, bad)
}

// resetPositionLocked 定格房间播放进度并暂停，取消尚未发出的 seek 广播
// （需持有 room.mu）。fileMismatch 自动暂停与 switchVideo 共用。
func (r *Room) resetPositionLocked() {
	r.cancelSeekSyncLocked()
	r.position = r.currentPos()
	r.anchor = time.Now()
	r.state = "paused"
	for mem := range r.members {
		mem.state = "paused"
	}
}

// applySwitchVideoLocked 处理成员的 switchVideo（Issue #16，需持有 room.mu）：
//   - videoEpoch 递增；发起者成为新的参考片源切换者（refFile/refSize/refDuration/refHash）；
//   - 发起者立即对齐新世代；其他成员只重置播放状态，不提升 videoEpoch
//     （→ computeFileMatchLocked 返回 "pending"，需重新选片并上报 fileInfo 校验）；
//   - 房间播放状态重置为 paused @ 0（取消 pending seek）；
//
// 返回 members 广播消息。调用方负责广播 switchVideo 的 sync 与 members。
func (r *Room) applySwitchVideoLocked(initiator *Member, msg Msg) Msg {
	r.videoEpoch++
	// 发起者的新片源成为房间参考；用临时成员套用"文件变化清旧明细"的规则，
	// 再一并写回发起者与参考，避免 duration=0 时把旧时长带到新片上。
	cand := &Member{name: initiator.name, file: initiator.file, size: initiator.size, duration: initiator.duration, fileHash: initiator.fileHash}
	if msg.File != "" && msg.File != cand.file {
		cand.file = msg.File
		cand.duration = 0
		cand.size = 0
		cand.fileHash = ""
	} else if msg.File != "" {
		cand.file = msg.File
	}
	if msg.Size > 0 {
		cand.size = msg.Size
	}
	if msg.Duration > 0 && !math.IsNaN(msg.Duration) && !math.IsInf(msg.Duration, 0) {
		cand.duration = msg.Duration
	}
	if hash := normalizeFileHash(msg.FileHash); hash != "" {
		cand.fileHash = hash
	}
	initiator.file, initiator.size, initiator.duration, initiator.fileHash = cand.file, cand.size, cand.duration, cand.fileHash
	initiator.videoEpoch = r.videoEpoch
	initiator.state = "paused"
	initiator.lastPos = 0
	initiator.driftWarned = false
	setRoomRef(r, initiator)
	r.refSwitcher = initiator.name
	// 其他成员：只重置播放状态，不提升 videoEpoch（保持 pending 直到上报 fileInfo）。
	for mem := range r.members {
		if mem == initiator {
			continue
		}
		mem.state = "paused"
		mem.lastPos = 0
		mem.driftWarned = false
	}
	// 房间播放状态重置为 paused @ 0，取消 pending seek。
	r.cancelSeekSyncLocked()
	r.state = "paused"
	r.position = 0
	r.anchor = time.Now()
	return r.membersMsg(r.memberInfos())
}

// hasValidSwitchFile 判断 switchVideo / fileInfo 是否携带了有效的片源信息：
// 文件名非空、或 Quick Hash 合法、或时长 > 0 且为有限数。
func hasValidSwitchFile(msg Msg) bool {
	if strings.TrimSpace(msg.File) != "" {
		return true
	}
	if normalizeFileHash(msg.FileHash) != "" {
		return true
	}
	return msg.Duration > 0 && !math.IsNaN(msg.Duration) && !math.IsInf(msg.Duration, 0)
}

// applyFileInfoLocked 处理成员上报的 fileInfo（需持有 room.mu）：
//   - 文件变化时清空旧的时长/大小/哈希；同一文件的 0/非法时长只是"尚未读出"，
//     不覆盖已展示的有效值；
//   - 接受有效 fileInfo 时成员对齐到当前房间世代（m.videoEpoch = r.videoEpoch）；
//   - 房间还没有参考片源时，用第一个上报的成员建立参考，并记录 refSwitcher；
//   - 发起 switchVideo 的成员（m.name == r.refSwitcher 且世代已对齐）后续补报的
//     时长/哈希/大小会更新到参考（覆盖"先 switchVideo 后 duration/hash 晚到"的场景）；
//   - 房主更新自己的片源且没有其他在线成员匹配到不同参考时，参考同步为房主最新值；
//   - 房间正在播放且有成员变为不一致时自动暂停。
//
// 返回 members 广播消息与是否触发了自动暂停。
func (m *Member) applyFileInfoLocked(msg Msg) (Msg, bool) {
	r := m.room
	fileChanged := msg.File != "" && msg.File != m.file
	if fileChanged {
		m.file = msg.File
		m.duration = 0
		m.size = 0
		m.fileHash = ""
	}
	if msg.Size > 0 {
		m.size = msg.Size
	}
	if msg.Duration > 0 && !math.IsNaN(msg.Duration) && !math.IsInf(msg.Duration, 0) {
		m.duration = msg.Duration
	}
	if hash := normalizeFileHash(msg.FileHash); hash != "" {
		m.fileHash = hash
	}
	// Issue #16：接受有效 fileInfo 即对齐到当前房间片源世代。
	if m.hasFileInfo() {
		m.videoEpoch = r.videoEpoch
	}

	if !roomHasRef(r) && m.hasFileInfo() {
		setRoomRef(r, m)
	} else if m.name != "" && m.name == r.refSwitcher && m.videoEpoch == r.videoEpoch && m.file == r.refFile {
		// 参考由该成员建立/切换（switchVideo 或首个 fileInfo），后续补报的
		// duration / hash / size 更新到参考（例如 switchVideo 时 duration=0，随后 fileInfo 补上时长）。
		setRoomRefDetails(r, m)
	} else if m.name == r.host && m.name != "" && m.hasFileInfo() {
		// 房主更新自己的片源：只要没有其他在线成员正按旧参考判定为 ok，
		// 就把参考同步为房主最新值（覆盖"先报时长后报哈希""单人房主换片"等场景）。
		othersAllOk := true
		for mem := range r.members {
			if mem == m {
				continue
			}
			if computeFileMatchLocked(r, mem) == "ok" {
				othersAllOk = false
				break
			}
		}
		if othersAllOk {
			setRoomRef(r, m)
		}
	}
	members := r.memberInfos()
	msgOut := r.membersMsg(members)
	paused := r.autoPauseLocked(m.name)
	return msgOut, paused
}

// setRoomRef 把成员当前片源写入房间参考，并记录为参考切换者。
func setRoomRef(r *Room, m *Member) {
	setRoomRefDetails(r, m)
	r.refSwitcher = m.name
}

// setRoomRefDetails 只更新参考片源的明细字段（不改变 refSwitcher）。
func setRoomRefDetails(r *Room, m *Member) {
	r.refFile = m.file
	r.refSize = m.size
	r.refDuration = m.duration
	r.refHash = m.fileHash
}

// applyRoomConfig 把房间级片源/校验配置写入消息（随 hello 与 members 下发）。
func (r *Room) applyRoomConfig(msg *Msg) {
	msg.VerifyMode = r.verifyMode
	msg.Host = r.host
	msg.RefFile = r.refFile
	msg.RefSize = r.refSize
	msg.RefDuration = r.refDuration
	msg.RefHash = r.refHash
	msg.VideoEpoch = r.videoEpoch
	msg.RefSwitcher = r.refSwitcher
}

// membersMsg 构造 members 广播：成员列表 + 房主 + 校验模式 + 参考片源。
func (r *Room) membersMsg(members []MemberInfo) Msg {
	msg := Msg{Type: "members", Members: members}
	r.applyRoomConfig(&msg)
	return msg
}

// helloMsg 构造 hello 全量状态：hello 也携带房主、校验模式与参考片源。
func (r *Room) helloMsg(state string, pos float64, anchorMs int64, rate float64, members []MemberInfo, created bool, voiceURL, voiceToken string) Msg {
	msg := Msg{
		Type: "hello", Room: r.code, State: state, Position: pos, AnchorMs: anchorMs, Rate: rate,
		Members: members, Created: created, VoiceUrl: voiceURL, VoiceToken: voiceToken,
	}
	r.applyRoomConfig(&msg)
	return msg
}

func (r *Room) broadcast(m *Member, msg Msg) {
	data, _ := json.Marshal(msg)
	for mem := range r.members {
		if mem == m && msg.Type == "sync" {
			continue // 发起者本地已执行，不需要回显（hello 除外）
		}
		select {
		case mem.send <- data:
		default: // 发送缓冲满，踢掉
			go mem.close("send buffer full")
		}
	}
}

func (m *Member) close(reason string) {
	m.closed.Do(func() {
		if m.room != nil {
			room := m.room
			room.mu.Lock()
			delete(room.members, m)
			superseded := m.superseded
			hostChanged := false
			// 房主离开/断线：转给最早入房的在线成员；没有在线成员时清空 host，
			// 下一个加入者会成为新一任房主。被同名新连接接管的旧连接不再动房主。
			if !superseded && m.name == room.host && room.host != "" {
				room.host = ""
				var next *Member
				for mem := range room.members {
					if next == nil || mem.joinedSeq < next.joinedSeq {
						next = mem
					}
				}
				if next != nil {
					room.host = next.name
				}
				hostChanged = true
			}
			members := room.memberInfos()
			room.mu.Unlock()
			if !superseded {
				room.broadcast(nil, Msg{Type: "leave", Name: m.name})
				room.broadcast(nil, room.membersMsg(members))
				if hostChanged {
					log.Printf("[room %s] host=%q (was %q)", room.code, room.host, m.name)
				}
			}
			cleanupRoom(room)
		}
		close(m.done)
		m.conn.Close()
	})
}

// cleanupRoom 只把房间标记为"空"，不销毁。
//
// v0.3 之前是最后一个成员一离开就 delete(rooms, code)，于是任何一次短暂断线
// （手机切后台、WiFi 抖动、心跳超时）都会让重连的客户端拿到一个全新房间：
// 房间码失效、进度归零，用户看到的就是"时不时跳回片头"。
// 现在交给 reaper 在 EMPTY_ROOM_TTL 后回收，房间状态可以跨断线保留。
func cleanupRoom(r *Room) {
	r.mu.Lock()
	if len(r.members) == 0 {
		r.emptySince = time.Now()
	} else {
		r.emptySince = time.Time{}
	}
	r.mu.Unlock()
}

// ---------- 房间码规范 ----------

// 自定义房间名规则（Issue #17）：
// 1. 1~6 个 Unicode 字符（按 rune 计数，中文一个字算 1 个字符）；
// 2. 仅允许汉字、英文字母（大小写均可，入库前统一转大写）和数字 0-9；
// 3. 去掉首尾空白后再做上述校验。
// 房间码在 map 里的键始终是规范化后的形式（大写英文），因此英文房间名大小写不敏感。
const invalidRoomCodeMsg = "房间名最多 6 个字符，仅支持中文、英文字母和数字"

// normalizeRoomCode 去掉首尾空白，并把 ASCII a-z 转成 A-Z。
// 汉字与数字保持不变；其它字符也原样保留，交给 validateRoomCode 拒绝（报错时要告诉用户输入了什么）。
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

// validateRoomCode 校验已经 normalizeRoomCode 过的房间名。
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

// ---------- 房间操作 ----------

// createRoomAtomic 在 hubMu 保护下原子地创建房间：
//   - code 非空且已存在 → 返回 nil,false（由调用方给出“房间已存在”错误）；
//   - code 为空 → 在锁内生成一个不冲突的随机 6 位房间码（极端情况下重试）；
//   - 成功 → 返回新建的房间，created=true。
//
// 已存在判断与插入必须在同一把锁内完成，否则两个并发 create 可能都通过“不存在”检查并互相覆盖。
func createRoomAtomic(code, password, verifyMode string) (*Room, bool) {
	hubMu.Lock()
	defer hubMu.Unlock()
	if code == "" {
		for i := 0; i < 64; i++ {
			c := randomCode()
			if _, exists := rooms[c]; !exists {
				code = c
				break
			}
		}
		if code == "" {
			return nil, false
		}
	} else if _, exists := rooms[code]; exists {
		return nil, false
	}
	r := newRoom(code, password, verifyMode)
	rooms[code] = r
	return r, true
}

// joinRoomAtomic 在 hubMu 保护下查找已存在的房间。
func joinRoomAtomic(code string) (*Room, bool) {
	hubMu.Lock()
	defer hubMu.Unlock()
	r, ok := rooms[code]
	return r, ok
}

func newRoom(code, password, verifyMode string) *Room {
	mode, ok := normalizeVerifyMode(verifyMode)
	if !ok {
		mode = VerifyModeStrict
	}
	return &Room{
		code:       code,
		password:   password,
		state:      "paused",
		rate:       1.0,
		members:    map[*Member]bool{},
		created:    time.Now(),
		verifyMode: mode,
		videoEpoch: 1, // Issue #16：片源世代从 1 开始，switchVideo 时递增
	}
}

// getOrCreateRoom 返回房间以及“本次是否新建”。
// 注意：传入一个不存在但非空的 code 也会新建房间（兼容旧客户端），
// 新建标记通过 hello.created 告知客户端。
func getOrCreateRoom(code, password, verifyMode string) (*Room, bool) {
	hubMu.Lock()
	defer hubMu.Unlock()
	r, ok := rooms[code]
	created := false
	if !ok {
		r = newRoom(code, password, verifyMode)
		rooms[code] = r
		created = true
	}
	return r, created
}

func randomCode() string {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

// ---------- WebSocket 主逻辑 ----------

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     func(r *http.Request) bool { return true }, // 客户端为原生应用，无 Origin 限制
}

func serveWS(w http.ResponseWriter, req *http.Request) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	m := &Member{conn: conn, send: make(chan []byte, 64), done: make(chan struct{}), state: "paused", lastHB: time.Now()}
	go m.writeLoop()
	m.readLoop()
}

func (m *Member) writeLoop() {
	ping := time.NewTicker(PING_PERIOD)
	defer ping.Stop()
	for {
		select {
		case <-m.done:
			return
		case data, ok := <-m.send:
			if !ok {
				return
			}
			if err := m.writeMessage(websocket.TextMessage, data); err != nil {
				m.close("write error")
				return
			}
		case <-ping.C:
			if err := m.writeMessage(websocket.PingMessage, nil); err != nil {
				m.close("ping error")
				return
			}
		}
	}
}

func (m *Member) sendErr(typ, text string) {
	data, _ := json.Marshal(Msg{Type: typ, Error: text})
	select {
	case m.send <- data:
	default:
	}
}

// writeMessage 串行化所有 WebSocket 写操作。gorilla/websocket 只允许一个并发写者。
func (m *Member) writeMessage(messageType int, data []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return m.conn.WriteMessage(messageType, data)
}

// sendFatalErr 在关闭连接前同步写出致命错误。
// 普通 sendErr 只把数据放进异步队列，readLoop 随即 return 时可能先关闭连接，
// 导致客户端只看到 EOF 而看不到 joinError。
func (m *Member) sendFatalErr(typ, text string) {
	data, _ := json.Marshal(Msg{Type: typ, Error: text})
	if err := m.writeMessage(websocket.TextMessage, data); err != nil {
		log.Printf("send %s to %s failed: %v", typ, m.conn.RemoteAddr(), err)
	}
}

func (m *Member) readLoop() {
	defer m.close("read end")
	m.conn.SetReadLimit(8 * 1024)
	m.conn.SetReadDeadline(time.Now().Add(PONG_TIMEOUT))
	m.conn.SetPongHandler(func(string) error {
		m.conn.SetReadDeadline(time.Now().Add(PONG_TIMEOUT))
		return nil
	})

	var joined bool
	for {
		messageType, data, err := m.conn.ReadMessage()
		if err != nil {
			return
		}
		// 限流
		now := time.Now()
		if now.Sub(m.quotaAt) > time.Second {
			m.quotaAt, m.quota = now, RATE_LIMIT
		}
		m.quota--
		if m.quota < 0 {
			m.sendErr("error", "rate limit exceeded")
			continue
		}

		// 同步协议只接受 UTF-8 JSON 文本帧；同内容的二进制帧不能执行控制命令。
		if messageType != websocket.TextMessage {
			continue
		}

		var msg Msg
		if err := json.Unmarshal(data, &msg); err != nil {
			m.sendErr("error", "bad json")
			continue
		}

		if !joined {
			if msg.Type != "join" {
				m.sendErr("error", "join first")
				continue
			}
			if err := m.handleJoin(msg); err != "" {
				m.sendFatalErr("joinError", err)
				return
			}
			joined = true
			continue
		}

		// 调试日志：把每条控制消息连同操作者与位置记下来，
		// 排查"谁把房间拉回片头"时第一眼就能看到。
		switch msg.Type {
		case "play", "pause", "seek", "heartbeat":
			if msg.Type != "heartbeat" {
				log.Printf("[msg] %s %s pos=%.2f rate=%.2f", m.name, msg.Type, msg.Position, msg.Rate)
			}
		}

		m.room.mu.Lock()
		switch msg.Type {
		case "play":
			// 整条命令先校验再落库：非法 position 不得仍把房间切成 playing。
			p, ok := sanitizePos(msg.Position)
			if !ok {
				log.Printf("[room %s] 丢弃异常 play 命令 position=%v by %s", m.room.code, msg.Position, m.name)
				break
			}
			// Issue #18 房间级播放拦截：房间已有参考片源时，任何在线成员
			// 文件校验不是 ok 就拒绝 play，房间状态保持不变。
			if refReadyForPlay(m.room) {
				if bad := m.room.mismatchedMembersLocked(); len(bad) > 0 {
					text := mismatchMessage(m.room, bad)
					log.Printf("[room %s] 拦截 play by %s：%s", m.room.code, m.name, mismatchSummary(m.room, bad))
					m.sendCodeError(CodeFileMismatch, text)
					// 让发起者本地播放器弹回 paused，而不是继续播。
					m.sendMsg(Msg{
						Type: "sync", State: "paused", Position: m.room.currentPos(),
						AnchorMs: time.Now().UnixMilli(), Rate: m.room.rate, Reason: "fileMismatch",
					})
					break
				}
			}
			m.room.cancelSeekSyncLocked()
			m.room.position = p
			m.room.anchor = time.Now()
			m.room.state = "playing"
			if msg.Rate > 0 && msg.Rate < 8 {
				m.room.rate = msg.Rate
			}
			m.state = "playing"
			m.room.broadcastSyncLocked(m)
		case "pause":
			// 与 play 一样，非法 position 必须整条忽略，不能改变状态或锚点。
			p, ok := sanitizePos(msg.Position)
			if !ok {
				log.Printf("[room %s] 丢弃异常 pause 命令 position=%v by %s", m.room.code, msg.Position, m.name)
				break
			}
			m.room.cancelSeekSyncLocked()
			m.room.position = p
			m.room.anchor = time.Now()
			m.room.state = "paused"
			m.state = "paused"
			m.room.broadcastSyncLocked(m)
		case "seek":
			p, ok := sanitizePos(msg.Position)
			if !ok {
				log.Printf("[room %s] 丢弃异常位置 %v（seek by %s）", m.room.code, msg.Position, m.name)
				break
			}
			// 120ms 尾沿防抖：只广播最后一次，并保留最后操作者身份。
			m.room.applySeekLocked(m, p)
		case "heartbeat":
			m.lastHB = time.Now()
			// 心跳位置只用于漂移判定，脏数据同样要挡：否则一个 0 会让服务端
			// 认为该成员落后了几十秒，进而给它发 forceSeek。
			if p, ok := sanitizePos(msg.Position); ok {
				m.lastPos = p
			} else {
				m.room.mu.Unlock()
				continue
			}
			if msg.Rate > 0 {
				m.rate = msg.Rate
			}
			m.room.checkDriftLocked(m)
		case "memberState":
			if msg.State == "buffering" || msg.State == "playing" || msg.State == "paused" {
				m.state = msg.State
				members := m.room.memberInfos()
				msgOut := m.room.membersMsg(members)
				m.room.mu.Unlock()
				m.room.broadcast(nil, msgOut)
				continue
			}
		case "fileInfo":
			msgOut, _ := m.applyFileInfoLocked(msg)
			m.room.mu.Unlock()
			m.room.broadcast(nil, msgOut)
			continue
		case "switchVideo":
			// Issue #16：房内换片——不离开房间、不断语音，房间回到 paused@0，
			// 其他成员收到 sync(reason=switchVideo) 并被要求重新选片（videoEpoch 落后 → pending）。
			if !hasValidSwitchFile(msg) {
				log.Printf("[room %s] 忽略无效 switchVideo（无有效片源信息）by %s", m.room.code, m.name)
				m.room.mu.Unlock()
				m.sendErr("error", "switchVideo 需要有效的片源信息（file/fileHash/duration）")
				continue
			}
			membersOut := m.room.applySwitchVideoLocked(m, msg)
			// 通知其他在线成员：房间已重置为 paused @ 0，需重新选片并校验（不回显给发起者）。
			m.room.broadcast(m, Msg{Type: "sync", State: "paused", Position: 0, Rate: m.room.rate,
				AnchorMs: m.room.anchor.UnixMilli(), Operator: m.name, Reason: "switchVideo",
				File: m.room.refFile, VideoEpoch: m.room.videoEpoch})
			m.room.mu.Unlock()
			m.room.broadcast(nil, membersOut)
			continue
		case "roomConfig":
			// 仅房主可修改校验模式。
			if m.name != m.room.host || m.room.host == "" {
				log.Printf("[room %s] 拒绝 %s 修改校验模式：仅房主可操作", m.room.code, m.name)
				m.room.mu.Unlock()
				m.sendCodeError(CodeHostOnly, "只有房主可以修改校验模式")
				continue
			}
			mode, ok := normalizeVerifyMode(msg.VerifyMode)
			if !ok || strings.TrimSpace(msg.VerifyMode) == "" {
				m.room.mu.Unlock()
				m.sendCodeError("INVALID_VERIFY_MODE", "校验模式只能是 strict 或 lenient")
				continue
			}
			if mode != m.room.verifyMode {
				m.room.verifyMode = mode
				log.Printf("[room %s] 校验模式切换为 %s（房主 %s）", m.room.code, mode, m.name)
			}
			m.room.autoPauseLocked(m.name)
			members := m.room.memberInfos()
			msgOut := m.room.membersMsg(members)
			m.room.mu.Unlock()
			m.room.broadcast(nil, msgOut)
			continue
		case "chat", "leave":
			// 预留
		}
		m.room.mu.Unlock()
	}
}

func (m *Member) handleJoin(msg Msg) string {
	if msg.Name == "" {
		return "name required"
	}
	code := normalizeRoomCode(msg.Room)
	action := strings.ToLower(strings.TrimSpace(msg.Action))
	if action != "" && action != "create" && action != "join" {
		return "unknown action: " + msg.Action + " (expected create/join)"
	}

	verifyMode, okMode := normalizeVerifyMode(msg.VerifyMode)
	if !okMode {
		verifyMode = VerifyModeStrict
	}

	var r *Room
	var created bool
	switch action {
	case "create":
		// 显式创建：自定义房间名必须合法；房间已存在时绝不静默加入。
		if code != "" {
			if err := validateRoomCode(code); err != nil {
				return err.Error()
			}
		}
		var ok bool
		r, ok = createRoomAtomic(code, msg.Password, verifyMode)
		if !ok {
			if code == "" {
				return "无法生成房间码，请重试"
			}
			return "房间已存在，请换一个房间名或改为加入房间"
		}
		created = true
	case "join":
		// 显式加入：房间必须已存在，绝不自动新建。
		if code == "" {
			return "请输入房间名"
		}
		if err := validateRoomCode(code); err != nil {
			return err.Error()
		}
		var ok bool
		r, ok = joinRoomAtomic(code)
		if !ok {
			return "房间不存在，请检查房间名是否正确"
		}
		created = false
	default:
		// action 为空：旧客户端 / 自动重连，保持“不存在则新建”的兼容语义。
		if code != "" {
			if err := validateRoomCode(code); err != nil {
				return err.Error()
			}
		}
		r, created = getOrCreateRoom(code, msg.Password, verifyMode)
	}

	r.mu.Lock()
	if r.password != "" && msg.Password != r.password {
		r.mu.Unlock()
		return "wrong room password"
	}
	if len(r.members) >= MAX_MEMBERS {
		r.mu.Unlock()
		return "room full (max " + strconv.Itoa(MAX_MEMBERS) + ")"
	}
	// 重名检查：旧连接超过 TAKEOVER_STALE 没有心跳，视为已断线的残留会话，
	// 允许新连接接管同名身份；否则仍然拒绝，避免两台设备同时用同一个昵称。
	var stale *Member
	for mem := range r.members {
		if mem.name == msg.Name {
			if time.Since(mem.lastHB) <= TAKEOVER_STALE {
				r.mu.Unlock()
				return "name already taken in room"
			}
			stale = mem
			break
		}
	}
	if stale != nil {
		delete(r.members, stale)
		stale.superseded = true
	}
	r.members[m] = true
	r.emptySince = time.Time{} // 有人回来了，取消空置计时
	m.room, m.name = r, msg.Name
	m.state = "paused"
	m.joinedSeq = nextJoinSeqLocked()
	// 房主规则（Issue #18）：创建者成为房主；房主离开后转给最早入房的在线成员；
	// 房间内没有在线成员时 host 为空，下一个加入者成为房主。
	// 被同名新连接接管的旧连接不改变已有房主。
	if r.host == "" && (stale == nil || stale.name != msg.Name) {
		r.host = m.name
	}
	state, pos, anchor, rate := r.snapshot()
	members := r.memberInfos()
	helloMsg := r.helloMsg(state, pos, anchor, rate, members, created, "", "")
	roomCfg := r.membersMsg(members)
	roomCode := r.code
	r.mu.Unlock()

	if stale != nil {
		// 锁外关闭，避免旧连接的清理回调再次获取房间锁造成死锁。
		go stale.close("superseded by reconnect")
		log.Printf("[room %s] %s takeover after stale connection", roomCode, m.name)
	}

	// 语音是可选伴生能力：配置缺失或签发失败时不下发字段，不影响普通入房。
	if voiceCfg.ready() {
		token, err := voiceCfg.token(roomCode, m.name)
		if err != nil {
			log.Printf("[room %s] voice token failed: %v", roomCode, err)
		} else {
			helloMsg.VoiceUrl, helloMsg.VoiceToken = voiceCfg.url, token
		}
	}

	// hello：全量状态
	hello, _ := json.Marshal(helloMsg)
	select {
	case m.send <- hello:
	default:
	}
	r.broadcast(nil, Msg{Type: "join", Name: m.name})
	r.broadcast(nil, roomCfg)
	log.Printf("[room %s] %s joined, %d members, host=%q", roomCode, m.name, len(members), helloMsg.Host)
	return ""
}

// 广播 sync（需持有 room.mu，operator 为发起者）。
func (r *Room) broadcastSyncLocked(operator *Member) {
	operatorName := ""
	if operator != nil {
		operatorName = operator.name
	}
	state, pos, anchor, rate := r.snapshot()
	r.broadcast(operator, Msg{Type: "sync", State: state, Position: pos, AnchorMs: anchor, Rate: rate, Operator: operatorName})
}

// cancelSeekSyncLocked 取消尚未发出的 seek 广播；后续 play/pause 已包含最新完整状态。
func (r *Room) cancelSeekSyncLocked() {
	r.seekSeq++
	if r.seekTimer != nil {
		r.seekTimer.Stop()
		r.seekTimer = nil
	}
	r.seekOperator = nil
}

// applySeekLocked 更新权威位置并重置尾沿定时器（需持有 room.mu）。
func (r *Room) applySeekLocked(operator *Member, position float64) {
	r.position = position
	r.anchor = time.Now()
	operator.state = r.state
	r.seekOperator = operator
	r.seekSeq++
	seq := r.seekSeq
	if r.seekTimer != nil {
		r.seekTimer.Stop()
	}
	r.seekTimer = time.AfterFunc(SEEK_DEBOUNCE, func() { r.emitSeekSync(seq) })
}

// emitSeekSync 只执行最新一代定时器，广播最后位置和最后操作者。
func (r *Room) emitSeekSync(seq uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq != r.seekSeq {
		return
	}
	r.seekTimer = nil
	operator := r.seekOperator
	r.seekOperator = nil
	r.broadcastSyncLocked(operator)
}

// 漂移检测：偏差 > DRIFT_HARD 时只纠正该成员。
//
// 原实现有三个问题，都是用户能直接感受到的：
//  1. 单次心跳就纠偏 → 解码卡顿一下就被 seek，画面一顿一顿；
//  2. broadcast 给全房间 → 一个成员的偏差把所有人都拽走；
//  3. 顺手重置 r.position/r.anchor → 房间权威进度被个别成员的异常值污染。
func (r *Room) checkDriftLocked(m *Member) {
	if r.state != "playing" {
		m.driftWarned = false
		return
	}
	expected := r.currentPos()
	drift := m.lastPos - expected
	if drift <= DRIFT_HARD && drift >= -DRIFT_HARD {
		m.driftWarned = false
		return
	}
	if !m.driftWarned {
		// 第一次只记标记，下一次心跳仍偏才动手
		m.driftWarned = true
		return
	}
	data, _ := json.Marshal(Msg{Type: "forceSeek", Position: expected, Operator: "server(drift)"})
	select {
	case m.send <- data:
		log.Printf("[room %s] drift %.2fs by %s -> forceSeek %.1f（仅纠正该成员）", r.code, drift, m.name, expected)
	default:
	}
}

// ---------- 房间过期清理 ----------

func reaper() {
	for {
		time.Sleep(time.Minute)
		hubMu.Lock()
		for code, r := range rooms {
			r.mu.Lock()
			empty := len(r.members) == 0
			expired := empty && !r.emptySince.IsZero() && time.Since(r.emptySince) > EMPTY_ROOM_TTL
			r.mu.Unlock()
			if expired {
				delete(rooms, code)
				log.Printf("[room %s] 空置超过 %s，已回收", code, EMPTY_ROOM_TTL)
			}
		}
		hubMu.Unlock()
	}
}

func main() {
	rand.Seed(time.Now().UnixNano())
	voiceCfg = loadVoiceConfig()
	if voiceCfg.ready() {
		log.Printf("[voice] token issuance enabled")
	} else {
		log.Printf("[voice] token issuance disabled (LIVEKIT_* incomplete)")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8995"
	}
	go reaper()

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		hubMu.Lock()
		n := len(rooms)
		hubMu.Unlock()
		w.Write([]byte(`{"status":"ok","rooms":` + strconv.Itoa(n) + `}`))
	})
	http.HandleFunc("/ws", serveWS)
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("syncwatch-server v0.4 ok"))
	})

	log.Printf("syncwatch-server listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
