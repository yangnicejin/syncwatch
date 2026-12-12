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
	"encoding/hex"
	"encoding/json"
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
)

// ---------- 消息 ----------

type Msg struct {
	Type     string       `json:"type"`
	Room     string       `json:"room,omitempty"`
	Password string       `json:"password,omitempty"`
	Name     string       `json:"name,omitempty"`
	Position float64      `json:"position,omitempty"`
	Rate     float64      `json:"rate,omitempty"`
	State    string       `json:"state,omitempty"` // playing/paused/buffering (memberState)
	Operator string       `json:"operator,omitempty"`
	AnchorMs int64        `json:"anchorMs,omitempty"`
	Error    string       `json:"error,omitempty"`
	File     string       `json:"file,omitempty"`
	Size     int64        `json:"size,omitempty"`
	Duration float64      `json:"duration,omitempty"`
	Members  []MemberInfo `json:"members,omitempty"`
	Reason   string       `json:"reason,omitempty"`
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
	Online   bool    `json:"online"`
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
	duration float64
	state    string // playing/paused/buffering
	lastHB   time.Time
	lastPos  float64
	rate     float64 // 最近一次心跳时的本地倍速
	quota    int     // 简单限流
	quotaAt  time.Time
	closed   sync.Once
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
	hubMu sync.Mutex
	rooms = map[string]*Room{}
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
		infos = append(infos, MemberInfo{Name: m.name, State: m.state, File: m.file, Duration: m.duration, Online: true})
	}
	return infos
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
			m.room.mu.Lock()
			delete(m.room.members, m)
			room := m.room
			superseded := m.superseded
			m.room.mu.Unlock()
			if !superseded {
				room.broadcast(nil, Msg{Type: "leave", Name: m.name})
				room.broadcast(nil, Msg{Type: "members", Members: room.memberInfos()})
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

// ---------- 房间操作 ----------

// getOrCreateRoom 返回房间以及“本次是否新建”。
// 注意：传入一个不存在但非空的 code 也会新建房间（兼容旧客户端），
// 新建标记通过 hello.created 告知客户端。
func getOrCreateRoom(code, password string) (*Room, bool) {
	hubMu.Lock()
	defer hubMu.Unlock()
	r, ok := rooms[code]
	created := false
	if !ok {
		r = &Room{
			code:     code,
			password: password,
			state:    "paused",
			rate:     1.0,
			members:  map[*Member]bool{},
			created:  time.Now(),
		}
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
				m.room.mu.Unlock()
				m.room.broadcast(nil, Msg{Type: "members", Members: members})
				continue
			}
		case "fileInfo":
			// 新文件名会重置旧时长；同一文件的 0/非法时长只是"尚未读出"，
			// 不得覆盖已经向其他成员展示的有效时长。
			if msg.File != "" && msg.File != m.file {
				m.file = msg.File
				m.duration = 0
			}
			if msg.Duration > 0 && !math.IsNaN(msg.Duration) && !math.IsInf(msg.Duration, 0) {
				m.duration = msg.Duration
			}
			members := m.room.memberInfos()
			m.room.mu.Unlock()
			m.room.broadcast(nil, Msg{Type: "members", Members: members})
			continue
		case "chat", "leave":
			// 预留
		}
		m.room.mu.Unlock()
	}
}

func (m *Member) handleJoin(msg Msg) string {
	if msg.Room == "" {
		msg.Room = randomCode() // 创建房间：服务器生成房间码
	}
	if msg.Name == "" {
		return "name required"
	}
	r, created := getOrCreateRoom(msg.Room, msg.Password)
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
	state, pos, anchor, rate := r.snapshot()
	members := r.memberInfos()
	r.mu.Unlock()

	if stale != nil {
		// 锁外关闭，避免旧连接的清理回调再次获取房间锁造成死锁。
		go stale.close("superseded by reconnect")
		log.Printf("[room %s] %s takeover after stale connection", r.code, m.name)
	}

	// 语音是可选伴生能力：配置缺失或签发失败时不下发字段，不影响普通入房。
	voiceURL, voiceToken := "", ""
	if voiceCfg.ready() {
		token, err := voiceCfg.token(r.code, m.name)
		if err != nil {
			log.Printf("[room %s] voice token failed: %v", r.code, err)
		} else {
			voiceURL, voiceToken = voiceCfg.url, token
		}
	}

	// hello：全量状态
	hello, _ := json.Marshal(Msg{Type: "hello", Room: r.code, State: state, Position: pos, AnchorMs: anchor, Rate: rate, Members: members, Created: created, VoiceUrl: voiceURL, VoiceToken: voiceToken})
	select {
	case m.send <- hello:
	default:
	}
	r.broadcast(nil, Msg{Type: "join", Name: m.name})
	r.broadcast(nil, Msg{Type: "members", Members: members})
	log.Printf("[room %s] %s joined, %d members", r.code, m.name, len(members))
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
