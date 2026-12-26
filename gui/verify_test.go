//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ---------- 测试专用：Wails 事件发射器的替身 ----------
// App 里所有界面事件都走 `emitEvent(name, data)` 这一个封装（app.go）。
// 生产环境它调用 wailsruntime.EventsEmit(a.ctx, ...)；Wails 的 runtime 在没有真实
// 生命周期 ctx 时会 log.Fatalf 把进程打挂，所以测试里用 a.emit = 替身来捕获事件。

type fakeEvents struct {
	mu  sync.Mutex
	evs []string
}

func (f *fakeEvents) emit(name string, _ ...interface{}) {
	f.mu.Lock()
	f.evs = append(f.evs, name)
	f.mu.Unlock()
}

func (f *fakeEvents) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.evs {
		if n == name {
			return true
		}
	}
	return false
}

// newTestApp 构造一个带事件替身的 App：emit 不再碰 Wails runtime。
func newTestApp() (*App, *fakeEvents) {
	fe := &fakeEvents{}
	a := NewApp()
	a.emit = fe.emit
	return a, fe
}

// Issue #18：片源一致性（Quick Hash 校验 / 房主 / 严格-宽松模式 / 双重播放拦截）的
// 纯逻辑测试。覆盖：
//   1) Msg / MemberInfo 的新字段序列化与反序列化（fileHash / verifyMode / ref* / code / fileMatch / isHost）；
//   2) SetFileInfo 发送的 fileInfo 含 file/size/duration/fileHash，且重连时原样重放 4 个字段；
//   3) SendRoomConfig 发送 {"type":"roomConfig","verifyMode":...}，非法模式本地拒绝；
//   4) hello / members 事件携带房主、校验模式与参考片源；error 带 code；sync 带 reason；
//   5) App 的房间级拦截判定 playBlockReason / isSelfMismatched 与 GetState 的新字段；
//   6) TogglePlay / onPlayerEvent("pause") / applyRemote("playing") / error(FILE_MISMATCH) 的拦截行为；
//   7) SetVerifyMode 的校验（未知模式、非房主、未进房）。

const (
	hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// captureSyncClient 搭一个假的 mpv 管道（net.Pipe）让 SyncClient 的 send() 能真正写到
// "服务器"，并返回通道读取写出的 JSON 消息。
func captureSyncClient(t *testing.T) (*SyncClient, chan []byte) {
	t.Helper()
	// 环回 TCP + 标准 websocket 握手：gorilla 的 WriteMessage 需要真实握手过的连接。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan *websocket.Conn, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- ws
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/ws", nil)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ws := <-accepted
	t.Cleanup(func() { _ = ws.Close() })

	sc := newSyncClient(nil, nil)
	sc.conn = conn
	msgs := make(chan []byte, 8)
	go func() {
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			msgs <- data
		}
	}()
	return sc, msgs
}

func readMsg(t *testing.T, msgs chan []byte) map[string]interface{} {
	t.Helper()
	select {
	case raw := <-msgs:
		var m map[string]interface{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("发送的消息不是合法 JSON: %v (%s)", err, raw)
		}
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("等待 SyncClient 发送消息超时")
		return nil
	}
}

func TestMsgAndMemberInfoJSONFields(t *testing.T) {
	// 服务端下发形状 → Msg 反序列化（字段名必须与服务端协议完全一致）。
	raw := `{
		"type":"members","host":"小明","verifyMode":"lenient",
		"refFile":"movie.mkv","refSize":1234567890,"refDuration":7200.5,"refHash":"` + hashA + `",
		"members":[
			{"name":"小明","state":"paused","file":"movie.mkv","duration":7200.5,"size":1234567890,
			 "fileHash":"` + hashA + `","fileMatch":"ok","isHost":true,"online":true},
			{"name":"小红","state":"paused","file":"other.mkv","duration":7200.5,"size":999,
			 "fileHash":"` + hashB + `","fileMatch":"mismatch","online":true}
		]
	}`
	var m Msg
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("Msg 解析失败: %v", err)
	}
	if m.Host != "小明" || m.VerifyMode != "lenient" || m.RefFile != "movie.mkv" ||
		m.RefSize != 1234567890 || m.RefDuration != 7200.5 || m.RefHash != hashA {
		t.Fatalf("房间级字段解析不完整: %+v", m)
	}
	if len(m.Members) != 2 {
		t.Fatalf("members 数量错误: %d", len(m.Members))
	}
	a, b := m.Members[0], m.Members[1]
	if a.FileHash != hashA || a.FileMatch != "ok" || !a.IsHost || a.Size != 1234567890 {
		t.Fatalf("成员 A 字段解析错误: %+v", a)
	}
	if b.FileHash != hashB || b.FileMatch != "mismatch" || b.IsHost || b.Size != 999 {
		t.Fatalf("成员 B 字段解析错误: %+v", b)
	}

	// 反向：客户端消息序列化的 JSON 字段名。
	joinRaw, _ := json.Marshal(Msg{Type: "join", Room: "ROOM01", Name: "小明", VerifyMode: "strict"})
	for _, want := range []string{`"verifyMode":"strict"`} {
		if !strings.Contains(string(joinRaw), want) {
			t.Fatalf("join 序列化缺少 %s: %s", want, joinRaw)
		}
	}
	fiRaw, _ := json.Marshal(Msg{Type: "fileInfo", File: "a.mkv", Size: 123, Duration: 12.3, FileHash: hashA})
	for _, want := range []string{`"type":"fileInfo"`, `"file":"a.mkv"`, `"size":123`, `"duration":12.3`, `"fileHash":"` + hashA + `"`} {
		if !strings.Contains(string(fiRaw), want) {
			t.Fatalf("fileInfo 序列化缺少 %s: %s", want, fiRaw)
		}
	}
	rcRaw, _ := json.Marshal(Msg{Type: "roomConfig", VerifyMode: "lenient"})
	if string(rcRaw) != `{"type":"roomConfig","verifyMode":"lenient"}` {
		t.Fatalf("roomConfig 序列化 = %s", rcRaw)
	}
	errRaw, _ := json.Marshal(Msg{Type: "error", Error: "片源校验未通过", Code: CodeFileMismatch})
	if !strings.Contains(string(errRaw), `"code":"FILE_MISMATCH"`) {
		t.Fatalf("error 序列化应带 code: %s", errRaw)
	}
}

// SetFileInfo 必须把 file/size/duration/fileHash 一起发出去。
func TestSetFileInfoSendsHash(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	if !sc.SetFileInfo("movie.mkv", 123, 90, "  "+strings.ToUpper(hashA)+"  ") {
		t.Fatal("有连接时 SetFileInfo 应报告发送成功")
	}
	m := readMsg(t, msgs)
	if m["type"] != "fileInfo" || m["file"] != "movie.mkv" || m["size"] != float64(123) ||
		m["duration"] != float64(90) || m["fileHash"] != hashA {
		t.Fatalf("fileInfo 字段不正确: %v", m)
	}
	// 非法哈希会被规范化成空串（等价于未上报），但仍要发送 fileInfo。
	if !sc.SetFileInfo("movie.mkv", 123, 90, "not-a-hash") {
		t.Fatal("哈希非法不应阻止 fileInfo 发送")
	}
	m = readMsg(t, msgs)
	if _, has := m["fileHash"]; has {
		t.Fatalf("非法哈希不应出现在报文里: %v", m)
	}
	if m["file"] != "movie.mkv" || m["size"] != float64(123) || m["duration"] != float64(90) {
		t.Fatalf("fileInfo 其余字段不正确: %v", m)
	}

	// 缓存：重连时 hello 的 !first 分支要用到 lastHash。
	sc.mu.Lock()
	gotHash := sc.lastHash
	sc.mu.Unlock()
	if gotHash != "" {
		// 上次 SetFileInfo 传了非法哈希，缓存也应为空串
		t.Fatalf("lastHash 应为空串，got %q", gotHash)
	}
	if !sc.SetFileInfo("movie.mkv", 123, 90, hashA) {
		t.Fatal("SetFileInfo 应成功")
	}
	_ = readMsg(t, msgs)
	sc.mu.Lock()
	gotHash, gotFile, gotDur, gotSize := sc.lastHash, sc.lastFile, sc.lastDur, sc.lastSize
	sc.mu.Unlock()
	if gotHash != hashA || gotFile != "movie.mkv" || gotDur != 90 || gotSize != 123 {
		t.Fatalf("缓存不完整: hash=%q file=%q dur=%v size=%d", gotHash, gotFile, gotDur, gotSize)
	}
}

// 重连回来的 hello 必须把 file/size/duration/fileHash 四个字段全部重放。
func TestReconnectReplaysFileInfoWithHash(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	sc.mu.Lock()
	sc.server, sc.room, sc.name = "127.0.0.1:1", "ROOM01", "小明"
	sc.mu.Unlock()

	// 首次 hello（helloDone=false）：不重放 fileInfo。
	sc.handle(Msg{Type: "hello", Room: "ROOM01", State: "paused"})
	select {
	case raw := <-msgs:
		t.Fatalf("首次 hello 不应重放 fileInfo: %s", raw)
	case <-time.After(80 * time.Millisecond):
	}

	// 模拟已上报过片源，然后再次收到 hello（= 自动重连回来）。
	sc.mu.Lock()
	sc.lastFile, sc.lastSize, sc.lastDur, sc.lastHash = "movie.mkv", 456, 120.5, hashA
	sc.mu.Unlock()
	sc.handle(Msg{Type: "hello", Room: "ROOM01", State: "paused"})

	m := readMsg(t, msgs)
	if m["type"] != "fileInfo" || m["file"] != "movie.mkv" || m["size"] != float64(456) ||
		m["duration"] != 120.5 || m["fileHash"] != hashA {
		t.Fatalf("重连 fileInfo 应重放 4 个字段: %v", m)
	}
}

func TestSendRoomConfig(t *testing.T) {
	sc, msgs := captureSyncClient(t)

	if err := sc.SendRoomConfig("lenient"); err != nil {
		t.Fatalf("SendRoomConfig(lenient) 失败: %v", err)
	}
	m := readMsg(t, msgs)
	if m["type"] != "roomConfig" || m["verifyMode"] != "lenient" {
		t.Fatalf("roomConfig 报文不正确: %v", m)
	}

	// 大小写/空白容错，规范为小写。
	if err := sc.SendRoomConfig("  STRICT "); err != nil {
		t.Fatalf("SendRoomConfig(STRICT) 失败: %v", err)
	}
	m = readMsg(t, msgs)
	if m["type"] != "roomConfig" || m["verifyMode"] != "strict" {
		t.Fatalf("roomConfig 应规范为 strict: %v", m)
	}

	// 非法模式本地拒绝，不产生任何报文。
	for _, bad := range []string{"", "  ", "loose", "strictx"} {
		if err := sc.SendRoomConfig(bad); err == nil {
			t.Errorf("非法校验模式 %q 应被本地拒绝", bad)
		}
	}
	select {
	case raw := <-msgs:
		t.Fatalf("非法模式不应发送任何报文: %s", raw)
	case <-time.After(80 * time.Millisecond):
	}

	// 未连接时报错。
	sc2 := newSyncClient(nil, nil)
	if err := sc2.SendRoomConfig("lenient"); err == nil {
		t.Fatal("未连接时 SendRoomConfig 应报错")
	}
}

// hello / members 事件透传房间级校验信息；sync 带 reason；error 带 code。
func TestSyncEventsCarryVerifyMeta(t *testing.T) {
	var events []SyncEvent
	sc := newSyncClient(func(ev SyncEvent) { events = append(events, ev) }, nil)

	sc.handle(Msg{
		Type: "hello", Room: "ROOM01", State: "paused", Host: "小明", VerifyMode: "strict",
		RefFile: "movie.mkv", RefSize: 999, RefDuration: 7200, RefHash: hashA,
		Members: []MemberInfo{{Name: "小明", FileMatch: "ok", IsHost: true, Online: true}},
	})
	if len(events) != 1 || events[0].Kind != "joined" {
		t.Fatalf("应产生 joined 事件: %+v", events)
	}
	d, _ := events[0].Data.(map[string]interface{})
	if d["host"] != "小明" || d["verifyMode"] != "strict" || d["refFile"] != "movie.mkv" ||
		d["refSize"] != int64(999) || d["refDuration"] != float64(7200) || d["refHash"] != hashA {
		t.Fatalf("joined 事件未携带房间级校验信息: %v", d)
	}
	// 客户端缓存同步更新
	host, mode, refFile, refSize, refDur, refHash := sc.RoomVerifyMeta()
	if host != "小明" || mode != "strict" || refFile != "movie.mkv" || refSize != 999 || refDur != 7200 || refHash != hashA {
		t.Fatalf("RoomVerifyMeta 不正确: host=%q mode=%q file=%q size=%d dur=%v hash=%q", host, mode, refFile, refSize, refDur, refHash)
	}

	events = nil
	sc.handle(Msg{
		Type: "members", Host: "小红", VerifyMode: "lenient", RefFile: "movie.mkv", RefDuration: 7200,
		Members: []MemberInfo{
			{Name: "小红", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小刚", FileMatch: "mismatch", Online: true},
		},
	})
	if len(events) != 1 || events[0].Kind != "members" {
		t.Fatalf("应产生 members 事件: %+v", events)
	}
	d, _ = events[0].Data.(map[string]interface{})
	if d["host"] != "小红" || d["verifyMode"] != "lenient" || d["refFile"] != "movie.mkv" || d["refDuration"] != float64(7200) {
		t.Fatalf("members 事件未携带房间级校验信息: %v", d)
	}
	ms, _ := d["members"].([]MemberInfo)
	if len(ms) != 2 || ms[1].FileMatch != "mismatch" || !ms[0].IsHost {
		t.Fatalf("members 事件载荷不正确: %+v", ms)
	}
	if _, m, _, _, _, _ := sc.RoomVerifyMeta(); m != "lenient" {
		t.Fatalf("verifyMode 应已更新为 lenient: %q", m)
	}

	// sync 带 reason（服务端 fileMismatch 自动暂停）
	events = nil
	sc.handle(Msg{Type: "sync", State: "paused", Position: 12, Reason: "fileMismatch", Operator: "小红"})
	if len(events) != 1 || events[0].Kind != "state" {
		t.Fatalf("应产生 state 事件: %+v", events)
	}
	d, _ = events[0].Data.(map[string]interface{})
	if d["reason"] != "fileMismatch" || d["state"] != "paused" || d["operator"] != "小红" {
		t.Fatalf("state 事件 reason 透传错误: %v", d)
	}
	// 普通 sync 的 reason 仍是 "sync"（兼容旧前端）
	events = nil
	sc.handle(Msg{Type: "sync", State: "playing", Position: 1})
	d, _ = events[0].Data.(map[string]interface{})
	if d["reason"] != "sync" {
		t.Fatalf("普通 sync 的 reason 应为 sync: %v", d)
	}

	// error 带 code
	events = nil
	sc.handle(Msg{Type: "error", Error: "片源校验未通过，无法播放", Code: CodeFileMismatch})
	if len(events) != 1 || events[0].Kind != "error" {
		t.Fatalf("应产生 error 事件: %+v", events)
	}
	d, _ = events[0].Data.(map[string]interface{})
	if d["code"] != CodeFileMismatch || d["message"] != "片源校验未通过，无法播放" {
		t.Fatalf("error 事件未携带 code/message: %v", d)
	}
}

func TestNormalizeVerifyMode(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"", VerifyModeStrict, true},
		{"  ", VerifyModeStrict, true},
		{"strict", VerifyModeStrict, true},
		{"STRICT", VerifyModeStrict, true},
		{" lenient ", VerifyModeLenient, true},
		{"LeNiEnT", VerifyModeLenient, true},
		{"loose", "", false},
		{"strictx", "", false},
	}
	for _, c := range cases {
		got, ok := normalizeVerifyMode(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("normalizeVerifyMode(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// ---------- App 侧：房间级校验状态与拦截判定 ----------

// verifyApp 构造一个"已在房间内"的 App：自己叫 阿豆，房主是 阿豆，房间参考 suffice 由调用方填。
func verifyApp(self, host, mode string, refHash string, refDuration float64, members []MemberInfo) *App {
	a, _ := newTestApp()
	a.selfName = self
	a.verifyHost = host
	a.verifyMode = mode
	a.refHash = refHash
	a.refDuration = refDuration
	a.roomMembers = members
	return a
}

func TestPlayBlockReasonAndSelfMismatch(t *testing.T) {
	mk := func(fileMatch, name string) MemberInfo {
		return MemberInfo{Name: name, FileMatch: fileMatch, Online: true}
	}

	// 1) 房间无参考片源（refHash 空且 refDuration<=0）→ 不拦截（旧房间/旧服务端行为不变）。
	a := verifyApp("阿豆", "阿豆", VerifyModeStrict, "", 0, []MemberInfo{mk("mismatch", "阿豆")})
	if got := a.playBlockReason(); got != "" {
		t.Fatalf("无参考片源不应拦截, got %q", got)
	}
	if a.isSelfMismatched() {
		t.Fatal("无参考片源时不应判定自己不一致")
	}

	// 2) 全员 ok → 不拦截。
	allOK := []MemberInfo{mk("ok", "阿豆"), mk("ok", "小红")}
	a = verifyApp("阿豆", "阿豆", VerifyModeStrict, hashA, 7200, allOK)
	if got := a.playBlockReason(); got != "" {
		t.Fatalf("全员 ok 不应拦截, got %q", got)
	}
	if a.isSelfMismatched() {
		t.Fatal("全员 ok 时不应判定自己不一致")
	}

	// 3) 任一在线成员 mismatch → 拦截；原因点名成员与校验模式。
	withBad := append([]MemberInfo(nil), allOK...)
	withBad = append(withBad, mk("mismatch", "小刚"))
	a = verifyApp("阿豆", "阿豆", VerifyModeStrict, hashA, 7200, withBad)
	reason := a.playBlockReason()
	if reason == "" {
		t.Fatal("有成员不一致时应拦截播放")
	}
	for _, want := range []string{"小刚", "不一致", "严格校验"} {
		if !strings.Contains(reason, want) {
			t.Errorf("拦截原因应包含 %q，got %q", want, reason)
		}
	}
	if a.isSelfMismatched() {
		t.Fatal("自己 ok 时 isSelfMismatched 应为 false")
	}

	// 4) 只有 pending 成员 → 同样拦截；原因里标"待校验"。
	pending := []MemberInfo{mk("ok", "阿豆"), mk("pending", "小红")}
	a = verifyApp("阿豆", "阿豆", VerifyModeLenient, hashA, 7200, pending)
	reason = a.playBlockReason()
	if reason == "" || !strings.Contains(reason, "小红") || !strings.Contains(reason, "待校验") || !strings.Contains(reason, "仅校验时长") {
		t.Fatalf("pending 拦截原因不正确: %q", reason)
	}

	// 5) 自己 mismatch → isSelfMismatched=true, 且拦截原因给出"重新选择/请房主切换"提示。
	selfBad := []MemberInfo{mk("mismatch", "阿豆"), mk("ok", "小红")}
	a = verifyApp("阿豆", "阿豆", VerifyModeStrict, hashA, 7200, selfBad)
	if !a.isSelfMismatched() {
		t.Fatal("自己 mismatch 时 isSelfMismatched 应为 true")
	}
	if r := a.playBlockReason(); !strings.Contains(r, "阿豆") || !strings.Contains(r, "重新选择") {
		t.Fatalf("自己不一致时的原因不正确: %q", r)
	}
	// 非房主看自己不一致：提示请房主切换
	a = verifyApp("小刚", "阿豆", VerifyModeStrict, hashA, 7200, []MemberInfo{mk("ok", "阿豆"), mk("mismatch", "小刚")})
	if !a.isSelfMismatched() {
		t.Fatal("自己 mismatch 时 isSelfMismatched 应为 true（非房主）")
	}
	if r := a.playBlockReason(); !strings.Contains(r, "请房主") {
		t.Fatalf("非房主不一致应提示请房主切换: %q", r)
	}

	// 6) 仅凭 refDuration（旧房间无 refHash）也要参与判定。
	a = verifyApp("阿豆", "阿豆", VerifyModeLenient, "", 7200, []MemberInfo{mk("ok", "阿豆"), mk("mismatch", "小刚")})
	if a.playBlockReason() == "" {
		t.Fatal("仅有 refDuration 时也应拦截不一致成员")
	}
	if a.isSelfMismatched() {
		t.Fatal("自己 ok 时 isSelfMismatched 应为 false")
	}
}

func TestGetStateExposesVerifyFields(t *testing.T) {
	sc := newSyncClient(nil, nil)
	a, _ := newTestApp()
	a.sync = sc
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.verifyMode = VerifyModeStrict
	a.refFile = "movie.mkv"
	a.refSize = 123
	a.refDuration = 7200
	a.refHash = hashA
	a.roomMembers = []MemberInfo{
		{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true},
		{Name: "小红", FileMatch: "mismatch", Online: true},
	}
	st := a.GetState()
	if st["host"] != "阿豆" || st["verifyMode"] != VerifyModeStrict || st["refFile"] != "movie.mkv" ||
		st["refSize"] != int64(123) || st["refDuration"] != float64(7200) || st["refHash"] != hashA ||
		st["myName"] != "阿豆" {
		t.Fatalf("GetState 未暴露房间级校验字段: %v", st)
	}
	if st["playBlocked"] != true || st["selfMismatch"] != false {
		t.Fatalf("playBlocked/selfMismatch 不正确: blocked=%v self=%v", st["playBlocked"], st["selfMismatch"])
	}
	if r, _ := st["playBlockReason"].(string); !strings.Contains(r, "小红") {
		t.Fatalf("playBlockReason 应点名小红: %q", r)
	}
}

// 本地起播（TogglePlay）被拦截：强制暂停、不发送 play，并推送 room:error 警告。
func TestTogglePlayBlockedDoesNotSendPlay(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	a, _ := newTestApp()
	a.sync = sc
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.verifyMode = VerifyModeStrict
	a.refHash = hashA
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{
		{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true},
		{Name: "小红", FileMatch: "mismatch", Online: true},
	}
	a.isPaused = true
	// 用一个"真实"的 Player 让 TogglePlay 能走通：net.Pipe 模拟 mpv IPC，记录写出的命令。
	p, serverCmds := newFakePlayer(t)
	a.player = p

	sc.mu.Lock()
	sc.helloDone = true
	sc.roomState = "paused"
	sc.mu.Unlock()

	paused, err := a.TogglePlay()
	if err != nil {
		t.Fatalf("被拦截时 TogglePlay 不应返回错误（保持暂停即可）: %v", err)
	}
	if !paused {
		t.Fatal("被拦截后必须仍处于暂停")
	}
	// 不能向服务器发 play
	select {
	case raw := <-msgs:
		t.Fatalf("被拦截时不应发送任何同步消息（尤其 play）: %s", raw)
	case <-time.After(100 * time.Millisecond):
	}
	// 必须向 mpv 下发 set pause=true
	if !waitPauseCmd(t, serverCmds, true) {
		t.Fatal("被拦截后应强制 mpv 暂停")
	}
	if !a.isPaused {
		t.Fatal("a.isPaused 应保持 true")
	}
}

// 本地直接解除暂停（mpv pause=false 属性事件）同样被拦回暂停，且不广播 play。
func TestPlayerUnpauseEventBlocked(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	a, _ := newTestApp()
	a.sync = sc
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.verifyMode = VerifyModeStrict
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{
		{Name: "阿豆", FileMatch: "pending", Online: true},
	}
	a.isPaused = false
	p, serverCmds := newFakePlayer(t)
	a.player = p
	sc.mu.Lock()
	sc.helloDone = true
	sc.roomState = "paused"
	sc.mu.Unlock()

	a.onPlayerEvent("pause", false)

	if !a.isPaused {
		t.Fatal("被拦截后应回到暂停状态")
	}
	select {
	case raw := <-msgs:
		t.Fatalf("被拦截时不应广播任何同步消息: %s", raw)
	case <-time.After(100 * time.Millisecond):
	}
	if !waitPauseCmd(t, serverCmds, true) {
		t.Fatal("被拦截后应立刻把 mpv 按回暂停")
	}
}

// 跟随远端播放被拒：远端 sync playing 时若自己不一致，保持暂停、不报 playing。
func TestApplyRemotePlayingBlockedWhenSelfMismatch(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	a, _ := newTestApp()
	a.sync = sc
	a.selfName = "阿豆"
	a.verifyHost = "红红"
	a.verifyMode = VerifyModeStrict
	a.refHash = hashA
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{
		{Name: "红红", FileMatch: "ok", IsHost: true, Online: true},
		{Name: "阿豆", FileMatch: "mismatch", Online: true},
	}
	p, serverCmds := newFakePlayer(t)
	a.player = p
	sc.mu.Lock()
	sc.helloDone = true
	sc.roomState = "paused"
	sc.mu.Unlock()

	a.applyRemote("playing", 30, 1.0)

	if !a.isPaused {
		t.Fatal("自己不一致时不应跟随远端播放")
	}
	if a.roomState == "playing" {
		t.Fatalf("roomState 不应被置为 playing: %q", a.roomState)
	}
	// 必须给 mpv 下发 pause=true，且不能出现 pause=false
	if !waitPauseCmd(t, serverCmds, true) {
		t.Fatal("applyRemote 应把 mpv 按在暂停")
	}
	// 不能向服务器回报 memberState=playing
	select {
	case raw := <-msgs:
		if strings.Contains(string(raw), `"memberState"`) && strings.Contains(string(raw), "playing") {
			t.Fatalf("被拦截时不应回报 playing: %s", raw)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

// 自己 ok 但别人不一致：远端 playing 也不该跟（房间级拦截，防服务端漏放行）。
func TestApplyRemotePlayingAllowedWhenAllOK(t *testing.T) {
	sc, _ := captureSyncClient(t)
	a, _ := newTestApp()
	a.sync = sc
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.verifyMode = VerifyModeStrict
	a.refHash = hashA
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{
		{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true},
		{Name: "小红", FileMatch: "ok", Online: true},
	}
	p, serverCmds := newFakePlayer(t)
	a.player = p
	sc.mu.Lock()
	sc.helloDone = true
	sc.roomState = "paused"
	sc.mu.Unlock()

	a.applyRemote("playing", 30, 1.0)
	if a.isPaused || a.roomState != "playing" {
		t.Fatalf("全员一致时应跟随播放: paused=%v state=%q", a.isPaused, a.roomState)
	}
	if !waitPauseCmd(t, serverCmds, false) {
		t.Fatal("全员一致时应下发 play（pause=false）")
	}
}

// 服务端 FILE_MISMATCH：强制暂停并通知前端。
func TestErrorFileMismatchForcesPause(t *testing.T) {
	a, _ := newTestApp()
	p, serverCmds := newFakePlayer(t)
	a.player = p
	a.isPaused = false
	a.connState = "connected"

	a.onSyncEvent(SyncEvent{Kind: "error", Data: map[string]interface{}{
		"message": "片源校验未通过，无法播放", "code": CodeFileMismatch,
	}})

	if !a.isPaused {
		t.Fatal("收到 FILE_MISMATCH 后必须强制暂停")
	}
	if a.connState == "disconnected" {
		t.Fatal("片源类错误不应把连接标成断开")
	}
	if !waitPauseCmd(t, serverCmds, true) {
		t.Fatal("FILE_MISMATCH 后应把 mpv 按在暂停")
	}
}

// sync reason=fileMismatch：同样强制暂停。
func TestSyncFileMismatchForcesPause(t *testing.T) {
	a, _ := newTestApp()
	p, serverCmds := newFakePlayer(t)
	a.player = p
	a.isPaused = false

	a.onSyncEvent(SyncEvent{Kind: "state", Data: map[string]interface{}{
		"state": "paused", "position": 12.0, "rate": 1.0, "operator": "小红", "reason": "fileMismatch",
	}})
	if !a.isPaused {
		t.Fatal("sync(fileMismatch) 后必须暂停")
	}
	if !waitPauseCmd(t, serverCmds, true) {
		t.Fatal("sync(fileMismatch) 后应把 mpv 按在暂停")
	}
}

// hello 事件把房主 / 校验模式 / 参考片源写进 App；members 事件同理。
func TestJoinedAndMembersEventsPopulateVerifyState(t *testing.T) {
	a, _ := newTestApp()
	a.onSyncEvent(SyncEvent{Kind: "joined", Data: map[string]interface{}{
		"room": "ROOM01", "created": true, "state": "paused", "position": 0.0, "rate": 1.0,
		"members": []MemberInfo{{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true}},
		"host":    "阿豆", "verifyMode": "strict", "refFile": "movie.mkv",
		"refSize": 123.0, "refDuration": 7200.0, "refHash": hashA,
	}})
	a.mu.Lock()
	host, mode, refFile, refSize, refDur, refHash := a.verifyHost, a.verifyMode, a.refFile, a.refSize, a.refDuration, a.refHash
	members := len(a.roomMembers)
	a.mu.Unlock()
	if host != "阿豆" || mode != "strict" || refFile != "movie.mkv" || refSize != 123 || refDur != 7200 || refHash != hashA || members != 1 {
		t.Fatalf("joined 事件未写入校验状态: host=%q mode=%q file=%q size=%d dur=%v hash=%q members=%d",
			host, mode, refFile, refSize, refDur, refHash, members)
	}

	a.onSyncEvent(SyncEvent{Kind: "members", Data: map[string]interface{}{
		"members": []MemberInfo{
			{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小红", FileMatch: "mismatch", Online: true},
		},
		"host": "小红", "verifyMode": "lenient", "refFile": "movie.mkv", "refDuration": 7200.0, "refHash": hashA,
	}})
	a.mu.Lock()
	host, mode = a.verifyHost, a.verifyMode
	bad := a.playBlockReasonLocked()
	self := a.isSelfMismatchedLocked()
	a.mu.Unlock()
	if host != "小红" || mode != "lenient" {
		t.Fatalf("members 事件未更新房主/模式: host=%q mode=%q", host, mode)
	}
	if bad == "" || !strings.Contains(bad, "小红") {
		t.Fatalf("members 事件后应出现拦截原因: %q", bad)
	}
	if self {
		t.Fatal("自己是 ok 时不应判定自己不一致")
	}
}

// SetVerifyMode：本地校验 + 房主限制 + 未进房报错。
func TestSetVerifyMode(t *testing.T) {
	a, _ := newTestApp()
	if err := a.SetVerifyMode("lenient"); err == nil {
		t.Fatal("未进房时 SetVerifyMode 应报错")
	}
	if err := a.SetVerifyMode("bogus"); err == nil {
		t.Fatal("非法模式应报错")
	}

	sc, msgs := captureSyncClient(t)
	a.sync = sc
	a.selfName = "阿豆"

	// 非房主：本地拒绝，不发报文
	a.verifyHost = "小红"
	if err := a.SetVerifyMode("lenient"); err == nil || !strings.Contains(err.Error(), "房主") {
		t.Fatalf("非房主应被本地拒绝: %v", err)
	}
	select {
	case raw := <-msgs:
		t.Fatalf("非房主不应发送 roomConfig: %s", raw)
	case <-time.After(80 * time.Millisecond):
	}

	// 房主：发出 roomConfig{verifyMode}
	a.verifyHost = "阿豆"
	if err := a.SetVerifyMode("lenient"); err != nil {
		t.Fatalf("房主 SetVerifyMode 失败: %v", err)
	}
	m := readMsg(t, msgs)
	if m["type"] != "roomConfig" || m["verifyMode"] != "lenient" {
		t.Fatalf("roomConfig 报文不正确: %v", m)
	}
}

// ---------- 测试辅助：假 mpv（记录下发给 mpv 的命令） ----------

// newFakePlayer 用 net.Pipe 模拟 mpv IPC：只读命令的 server 端（net.Pipe 是同步管道，
// 必须持续有读者，否则 Player.send 会阻塞），记录 set_property 命令；对带
// request_id 的 get_property（如 IsPaused 查 pause）回包，避免等 2 秒超时。
// 注意：fake mpv 不实现真正的 getRaw 协议回包逻辑（Player 必须并行读回包），
// 回包直接写到同一个 server 端连接（net.Pipe 是全双工的）。
func newFakePlayer(t *testing.T) (*Player, chan []byte) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = serverConn.Close(); _ = clientConn.Close() })
	p := newPlayer(nil, nil)
	p.conn = clientConn
	cmds := make(chan []byte, 32)

	go func() {
		sc := bufio.NewScanner(serverConn)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			var req struct {
				Command   []interface{} `json:"command"`
				RequestID int           `json:"request_id"`
			}
			if json.Unmarshal(line, &req) == nil && req.RequestID != 0 && len(req.Command) >= 2 {
				data := interface{}(nil)
				if name, _ := req.Command[1].(string); name == "pause" {
					data = false
				}
				resp, _ := json.Marshal(map[string]interface{}{"request_id": req.RequestID, "data": data, "error": "success"})
				// 响应必须异步写：net.Pipe 同步读写的写方会等读方就绪，跟正在等回包的 getRaw 互锁。
				select {
				case cmds <- nil:
				default:
				}
				_ = resp
				go func() {
					// 写成不带换行的紧凑 JSON 会与下一次写入粘连；mpv 每条响应也是一个 JSON 对象，
					// Player.readLoop 用 bufio.Scanner(行) 分割，所以这里加换行。
					serverConn.Write(append(resp, '\n'))
				}()
				continue
			}
			select {
			case cmds <- line:
			default:
			}
		}
	}()
	return p, cmds
}

// waitPauseCmd 等待 mpv 端收到 set_property pause <want> 命令（pause=true 表示按暂停）。
// 每条命令是一行 JSON：{"command":["set_property","pause",true]}。
func waitPauseCmd(t *testing.T, cmds chan []byte, want bool) bool {
	t.Helper()
	deadline := time.After(2 * time.Second)
	var seen []string
	for {
		select {
		case raw := <-cmds:
			s := string(raw)
			seen = append(seen, s)
			var cmd struct {
				Command []interface{} `json:"command"`
			}
			if json.Unmarshal(raw, &cmd) == nil && len(cmd.Command) == 3 &&
				cmd.Command[0] == "set_property" && cmd.Command[1] == "pause" {
				if b, ok := cmd.Command[2].(bool); ok && b == want {
					return true
				}
			}
		case <-deadline:
			t.Logf("已收到的 mpv 命令: %v", seen)
			return false
		}
	}
}
