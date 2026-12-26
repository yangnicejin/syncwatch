//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue #16：房内换片（switchVideo / fileInfo 对齐 / sync{reason:"switchVideo"}）测试。
// 覆盖：
//  1) Msg / MemberInfo 的 videoEpoch / refSwitcher 字段与 hello / members / sync 事件透传；
//  2) SyncClient.SwitchVideo 报文形状与本地缓存；
//  3) shouldInitiateSwitchLocked 决策矩阵（pending/mismatch + 房间有参考 + 参考不是我 → fileInfo；
//     ok / 我是 refSwitcher / 无参考 → switchVideo）；
//  4) switchVideoPath 不碰 WS / 语音字段、走 IPC loadfile + pause=true、按决策发 switchVideo 或
//     fileInfo，且 duration 事件到达后补发 fileInfo（带真实时长）；
//  5) 远端 sync{reason:"switchVideo"}：暂停 + 回 0 + 发 room:videoSwitched；
//  6) 取消选择（空路径）不改变任何状态。
//
// 注意：switchVideoPath 绝不调用 LeaveRoom / stopSync（不断 WS、不断 LiveKit 语音）。

// recordingEvents 捕获事件名与载荷，便于断言 room:videoSwitched / player:loaded 的字段。
type recordingEvents struct {
	mu   sync.Mutex
	evs  []string
	data map[string]interface{}
}

func (r *recordingEvents) emit(name string, data ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, name)
	if len(data) > 0 && r.data == nil {
		r.data = map[string]interface{}{}
	}
	if len(data) > 0 {
		r.data[name] = data[0]
	}
}

func (r *recordingEvents) has(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range r.evs {
		if n == name {
			return true
		}
	}
	return false
}

func (r *recordingEvents) payload(name string) (interface{}, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.data[name]
	return v, ok
}

func newRecordingApp() (*App, *recordingEvents) {
	re := &recordingEvents{}
	a := NewApp()
	a.emit = re.emit
	return a, re
}

// writeTempVideo 在临时目录写一个足够被 computeQuickHash 采样的假视频文件。
func writeTempVideo(t *testing.T, name string, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("写临时视频失败: %v", err)
	}
	return p
}

// mpvCmd 是下发给 mpv IPC 的 JSON 命令。
type mpvCmd struct {
	Command []interface{} `json:"command"`
}

// nextMpvCmd 从假 mpv 的命令通道里读一条命令（2 秒超时）。
func nextMpvCmd(t *testing.T, cmds chan []byte) mpvCmd {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case raw := <-cmds:
			if len(raw) == 0 {
				continue // fake mpv 的 get_property 响应占位
			}
			var c mpvCmd
			if json.Unmarshal(raw, &c) == nil {
				return c
			}
		case <-deadline:
			t.Fatal("等待 mpv 命令超时")
			return mpvCmd{}
		}
	}
}

// waitMpvCommand 依次读取 mpv 命令直到看到 want 开头（如 ["loadfile", path, "replace"]）。
func waitMpvCommand(t *testing.T, cmds chan []byte, want ...interface{}) bool {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case raw := <-cmds:
			if len(raw) == 0 {
				continue
			}
			var c mpvCmd
			if json.Unmarshal(raw, &c) != nil {
				continue
			}
			if len(c.Command) < len(want) {
				continue
			}
			match := true
			for i := range want {
				if c.Command[i] != want[i] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// TestMsgAndMemberInfoVideoEpochFields：协议字段名必须与服务端完全一致。
func TestMsgAndMemberInfoVideoEpochFields(t *testing.T) {
	raw := `{
		"type":"members","host":"小明","videoEpoch":3,"refSwitcher":"小红",
		"refFile":"new.mkv","refSize":42,"refDuration":60,"refHash":"` + hashA + `",
		"members":[
			{"name":"小明","state":"paused","fileMatch":"pending","online":true,"videoEpoch":2},
			{"name":"小红","state":"paused","fileMatch":"ok","isHost":true,"online":true,"videoEpoch":3}
		]
	}`
	var m Msg
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("Msg 解析失败: %v", err)
	}
	if m.VideoEpoch != 3 || m.RefSwitcher != "小红" || m.RefFile != "new.mkv" {
		t.Fatalf("videoEpoch / refSwitcher 解析错误: %+v", m)
	}
	if m.Members[0].VideoEpoch != 2 || m.Members[0].FileMatch != "pending" || m.Members[1].VideoEpoch != 3 {
		t.Fatalf("成员 videoEpoch 解析错误: %+v", m.Members)
	}

	// sync{reason:"switchVideo"} 也带 videoEpoch / file
	var syncMsg Msg
	if err := json.Unmarshal([]byte(`{"type":"sync","state":"paused","position":0,"rate":1,"anchorMs":1700000000000,"operator":"小红","reason":"switchVideo","file":"new.mkv","videoEpoch":4}`), &syncMsg); err != nil {
		t.Fatalf("sync 解析失败: %v", err)
	}
	if syncMsg.Reason != "switchVideo" || syncMsg.File != "new.mkv" || syncMsg.VideoEpoch != 4 || syncMsg.Operator != "小红" {
		t.Fatalf("sync switchVideo 字段错误: %+v", syncMsg)
	}

	// 反向：客户端发 switchVideo 的 JSON 字段名
	swRaw, _ := json.Marshal(Msg{Type: "switchVideo", File: "a.mkv", Size: 123, Duration: 0, FileHash: hashA})
	for _, want := range []string{`"type":"switchVideo"`, `"file":"a.mkv"`, `"size":123`, `"fileHash":"` + hashA + `"`} {
		if !strings.Contains(string(swRaw), want) {
			t.Fatalf("switchVideo 序列化缺少 %s: %s", want, swRaw)
		}
	}
}

// TestSwitchVideoSend 校验 SwitchVideo 报文与缓存更新。
func TestSwitchVideoSend(t *testing.T) {
	sc, msgs := captureSyncClient(t)
	if err := sc.SwitchVideo("movie.mkv", 456, 0, "  "+strings.ToUpper(hashA)+"  "); err != nil {
		t.Fatalf("SwitchVideo 失败: %v", err)
	}
	m := readMsg(t, msgs)
	if m["type"] != "switchVideo" || m["file"] != "movie.mkv" || m["size"] != float64(456) ||
		m["fileHash"] != hashA {
		t.Fatalf("switchVideo 报文不正确: %v", m)
	}
	if _, has := m["duration"]; has {
		t.Fatalf("duration=0 时不应出现 duration 字段（omitempty）: %v", m)
	}
	sc.mu.Lock()
	gotFile, gotSize, gotDur, gotHash := sc.lastFile, sc.lastSize, sc.lastDur, sc.lastHash
	sc.mu.Unlock()
	if gotFile != "movie.mkv" || gotSize != 456 || gotDur != 0 || gotHash != hashA {
		t.Fatalf("SwitchVideo 未更新缓存: file=%q size=%d dur=%v hash=%q", gotFile, gotSize, gotDur, gotHash)
	}

	// 无任何有效片源信息 → 本地拒绝，不发报文
	if err := sc.SwitchVideo("  ", 0, -1, "not-a-hash"); err == nil {
		t.Fatal("无有效片源信息时 SwitchVideo 应报错")
	}
	select {
	case raw := <-msgs:
		t.Fatalf("无效 switchVideo 不应发送任何报文: %s", raw)
	case <-time.After(80 * time.Millisecond):
	}

	// 带时长时正常序列化
	if err := sc.SwitchVideo("movie.mkv", 456, 90.5, hashA); err != nil {
		t.Fatalf("SwitchVideo 带时长失败: %v", err)
	}
	m = readMsg(t, msgs)
	if m["duration"] != float64(90.5) {
		t.Fatalf("带时长的 switchVideo duration 错误: %v", m)
	}
}

// TestSyncEventsCarryVideoMeta：hello / members / sync 事件透传 videoEpoch / refSwitcher / file。
func TestSyncEventsCarryVideoMeta(t *testing.T) {
	var events []SyncEvent
	sc := newSyncClient(func(ev SyncEvent) { events = append(events, ev) }, nil)

	sc.handle(Msg{
		Type: "hello", Room: "ROOM01", State: "paused", Host: "小明", VideoEpoch: 2, RefSwitcher: "小红",
		RefFile: "new.mkv", RefSize: 10, RefDuration: 60, RefHash: hashA,
		Members: []MemberInfo{{Name: "小明", FileMatch: "ok", IsHost: true, Online: true, VideoEpoch: 2}},
	})
	if len(events) != 1 || events[0].Kind != "joined" {
		t.Fatalf("应产生 joined 事件: %+v", events)
	}
	d, _ := events[0].Data.(map[string]interface{})
	if d["videoEpoch"] != 2 || d["refSwitcher"] != "小红" {
		t.Fatalf("joined 事件未携带 videoEpoch/refSwitcher: %v", d)
	}
	if epoch, sw := sc.RoomVideoMeta(); epoch != 2 || sw != "小红" {
		t.Fatalf("RoomVideoMeta 不正确: epoch=%d switcher=%q", epoch, sw)
	}

	events = nil
	sc.handle(Msg{
		Type: "members", Host: "小明", VideoEpoch: 3, RefSwitcher: "小明",
		Members: []MemberInfo{{Name: "小明", FileMatch: "ok", Online: true, VideoEpoch: 3}},
	})
	d, _ = events[0].Data.(map[string]interface{})
	if d["videoEpoch"] != 3 || d["refSwitcher"] != "小明" {
		t.Fatalf("members 事件未携带 videoEpoch/refSwitcher: %v", d)
	}

	// sync with reason=switchVideo: forward agent/file/videoEpoch/operator
	events = nil
	sc.handle(Msg{Type: "sync", State: "paused", Position: 0, Rate: 1, Operator: "小明", Reason: "switchVideo", File: "new.mkv", VideoEpoch: 3})
	if len(events) != 1 || events[0].Kind != "state" {
		t.Fatalf("应产生 state 事件: %+v", events)
	}
	d, _ = events[0].Data.(map[string]interface{})
	if d["reason"] != "switchVideo" || d["file"] != "new.mkv" || d["videoEpoch"] != 3 || d["operator"] != "小明" {
		t.Fatalf("sync switchVideo 事件字段缺失: %v", d)
	}
}

// TestShouldInitiateSwitchDecisionMatrix：docs §13.5 的客户端决策矩阵。
func TestShouldInitiateSwitchDecisionMatrix(t *testing.T) {
	mk := func(fileMatch string) []MemberInfo {
		return []MemberInfo{
			{Name: "阿豆", FileMatch: fileMatch, Online: true},
			{Name: "小红", FileMatch: "ok", Online: true},
		}
	}
	cases := []struct {
		name        string
		hasSync     bool
		hasRef      bool
		refSwitcher string
		selfName    string
		members     []MemberInfo
		want        bool
	}{
		{"未进房：只换本地播放器 → 视为发起", false, true, "小红", "阿豆", mk("mismatch"), true},
		{"房间无参考片源 → 发起（建立参考）", true, false, "", "阿豆", mk("pending"), true},
		{"自己 ok → 发起换片（成为新参考）", true, true, "小红", "阿豆", mk("ok"), true},
		{"自己 pending 且参考是别人 → 只 fileInfo 对齐", true, true, "小红", "阿豆", mk("pending"), false},
		{"自己 mismatch 且参考是别人 → 只 fileInfo 对齐", true, true, "小红", "阿豆", mk("mismatch"), false},
		{"自己就是 refSwitcher → 发起（可再次换片）", true, true, "阿豆", "阿豆", mk("ok"), true},
		{"自己是 refSwitcher 但自己 pending → 发起（可再次换片）", true, true, "阿豆", "阿豆", mk("pending"), true},
		{"成员列表里没有自己（按 pending 处理）→ 对齐", true, true, "小红", "阿豆", []MemberInfo{{Name: "小红", FileMatch: "ok", Online: true}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, _ := newTestApp()
			a.selfName = c.selfName
			a.refSwitcher = c.refSwitcher
			a.roomMembers = c.members
			if c.hasRef {
				a.refHash = hashA
				a.refDuration = 7200
			}
			if c.hasSync {
				a.sync = newSyncClient(nil, nil)
			}
			if got := a.shouldInitiateSwitchLocked(); got != c.want {
				t.Fatalf("shouldInitiateSwitchLocked() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestSwitchVideoPathSwitchInitiated：自己 ok 时选新片 → 发 switchVideo，走 IPC loadfile，
// 不碰 WS 连接与语音字段，并发出 player:loaded。
func TestSwitchVideoPathSwitchInitiated(t *testing.T) {
	a, re := newRecordingApp()
	p, mpvCmds := newFakePlayer(t)
	a.player = p
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.refHash = hashA
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true}}

	sc, msgs := captureSyncClient(t)
	// 模拟一个"已进房、有语音"的状态：WS 连接与语音凭据都设好，换片后必须原样保留。
	a.sync = sc
	a.connState = "connected"
	a.voiceURL = "wss://voice.example/livekit"
	a.voiceToken = "token-abc"

	path := writeTempVideo(t, "new-movie.mkv", strings.Repeat("x", 4096)+"hello")
	if err := a.switchVideoPath(path); err != nil {
		t.Fatalf("switchVideoPath 失败: %v", err)
	}

	// 1) mpv 收到了 loadfile(path, replace) + pause=true（不重启 mpv）
	if !waitMpvCommand(t, mpvCmds, "loadfile", path, "replace") {
		t.Fatal("mpv 应收到 [loadfile path replace]")
	}
	if !waitPauseCmd(t, mpvCmds, true) {
		t.Fatal("loadfile 后 mpv 应收到 pause=true")
	}

	// 2) 发的是 switchVideo（房间参考更新），不是 fileInfo
	m := readMsg(t, msgs)
	if m["type"] != "switchVideo" || m["file"] != "new-movie.mkv" || m["size"] != float64(4096+len("hello")) {
		t.Fatalf("应发送 switchVideo（file=new-movie.mkv）: %v", m)
	}

	// 3) 连接 / 语音 / 播放器全部保持原样，没有离房
	a.mu.Lock()
	gotSync, gotConn, gotVoiceURL, gotVoiceToken, gotPlayer := a.sync, a.connState, a.voiceURL, a.voiceToken, a.player
	gotName, gotDur, gotSent := a.videoName, a.videoDur, a.fileSent
	a.mu.Unlock()
	if gotSync != sc || gotPlayer != p {
		t.Fatal("换片不应替换 SyncClient 或播放器（走 IPC loadfile）")
	}
	if gotConn != "connected" || gotVoiceURL == "" || gotVoiceToken == "" {
		t.Fatalf("换片不应断开房间/语音: conn=%q voiceURL=%q voiceToken=%q", gotConn, gotVoiceURL, gotVoiceToken)
	}
	if gotName != "new-movie.mkv" || gotDur != 0 || gotSent {
		t.Fatalf("本地片源状态未重置: name=%q dur=%v sent=%v", gotName, gotDur, gotSent)
	}
	if re.has("room:left") {
		t.Fatal("换片绝不能发出 room:left")
	}
	if !re.has("player:loaded") {
		t.Fatal("换片应发出 player:loaded 让标题/UI 更新")
	}
}

// TestSwitchVideoPathAlignsWithExistingRef：自己 pending 且参考是别人 → 只发 fileInfo，
// 不发 switchVideo（不能再次递增 videoEpoch 把别人打成 pending）。
func TestSwitchVideoPathAlignsWithExistingRef(t *testing.T) {
	a, _ := newRecordingApp()
	p, mpvCmds := newFakePlayer(t)
	a.player = p
	a.selfName = "阿豆"
	a.verifyHost = "小红"
	a.refHash = hashA
	a.refDuration = 7200
	a.refSwitcher = "小红"
	a.videoEpoch = 2
	a.roomMembers = []MemberInfo{
		{Name: "小红", FileMatch: "ok", IsHost: true, Online: true, VideoEpoch: 2},
		{Name: "阿豆", FileMatch: "pending", Online: true, VideoEpoch: 1},
	}
	sc, msgs := captureSyncClient(t)
	a.sync = sc
	a.connState = "connected"

	path := writeTempVideo(t, "ref-copy.mkv", strings.Repeat("y", 4096))
	if err := a.switchVideoPath(path); err != nil {
		t.Fatalf("switchVideoPath 失败: %v", err)
	}
	if !waitMpvCommand(t, mpvCmds, "loadfile", path, "replace") {
		t.Fatal("mpv 应收到 loadfile 命令")
	}
	// 不应发出任何 switchVideo；duration 未知时 fileInfo 也暂不发（SetFileInfo 拒绝 dur<=0）
	select {
	case raw := <-msgs:
		t.Fatalf("对齐已有参考时不应发送任何报文（duration 未知时等 duration 事件）：%s", raw)
	case <-time.After(100 * time.Millisecond):
	}

	// duration 事件到达 → 必须补发 fileInfo（带真实时长 + 哈希），且不是 switchVideo
	a.onPlayerEvent("duration", 7200.0)
	m := readMsg(t, msgs)
	if m["type"] != "fileInfo" || m["file"] != "ref-copy.mkv" || m["duration"] != float64(7200) {
		t.Fatalf("duration 到达后应补发 fileInfo: %v", m)
	}
	if m["fileHash"] == "" || m["fileHash"] == nil {
		t.Fatalf("补发的 fileInfo 应带 Quick Hash: %v", m)
	}
}

// TestSwitchVideoPathFollowUpFileInfoAfterDuration：发起 switchVideo 时 duration=0，
// 新片 duration 事件到达后必须再补一次 fileInfo（即使 fileSent 已为 true）。
func TestSwitchVideoPathFollowUpFileInfoAfterDuration(t *testing.T) {
	a, _ := newRecordingApp()
	p, mpvCmds := newFakePlayer(t)
	a.player = p
	a.selfName = "阿豆"
	a.verifyHost = "阿豆"
	a.refHash = hashA
	a.refDuration = 7200
	a.roomMembers = []MemberInfo{{Name: "阿豆", FileMatch: "ok", IsHost: true, Online: true}}

	sc, msgs := captureSyncClient(t)
	a.sync = sc
	a.connState = "connected"

	path := writeTempVideo(t, "another.mkv", strings.Repeat("z", 4096))
	if err := a.switchVideoPath(path); err != nil {
		t.Fatalf("switchVideoPath 失败: %v", err)
	}
	if !waitMpvCommand(t, mpvCmds, "loadfile", path, "replace") {
		t.Fatal("mpv 应收到 loadfile 命令")
	}
	m := readMsg(t, msgs)
	if m["type"] != "switchVideo" || m["file"] != "another.mkv" {
		t.Fatalf("应发送 switchVideo: %v", m)
	}
	if _, has := m["duration"]; has {
		t.Fatalf("switchVideo 发出时 duration 应缺省（未知）: %v", m)
	}

	// 新片时长读出：必须补发 fileInfo 带真实时长
	a.onPlayerEvent("duration", 5400.5)
	m = readMsg(t, msgs)
	if m["type"] != "fileInfo" || m["file"] != "another.mkv" || m["duration"] != float64(5400.5) {
		t.Fatalf("duration 到达后应补发带真实时长的 fileInfo: %v", m)
	}

	// 再收到一次 duration（mpv 可能重复发）：不应再重复发送
	a.onPlayerEvent("duration", 5400.5)
	select {
	case raw := <-msgs:
		t.Fatalf("时长已上报后不应重复发送 fileInfo: %s", raw)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestSyncSwitchVideoPausesSeeksAndNotifies：远端 sync{reason:"switchVideo"} → mpv pause+seek 0，
// 发 room:videoSwitched{operator, file, videoEpoch}，且不断开房间/语音。
func TestSyncSwitchVideoPausesSeeksAndNotifies(t *testing.T) {
	a, re := newRecordingApp()
	p, mpvCmds := newFakePlayer(t)
	a.player = p
	a.isPaused = false
	a.roomState = "playing"
	a.selfName = "阿豆"
	a.connState = "connected"
	a.voiceURL = "wss://voice.example/livekit"
	a.voiceToken = "token-abc"

	a.onSyncEvent(SyncEvent{Kind: "state", Data: map[string]interface{}{
		"state": "paused", "position": 0.0, "rate": 1.0, "operator": "小红",
		"reason": "switchVideo", "file": "new.mkv", "videoEpoch": 3,
	}})

	if !a.isPaused {
		t.Fatal("收到 switchVideo 通知后必须暂停")
	}
	if !waitPauseCmd(t, mpvCmds, true) {
		t.Fatal("switchVideo 通知后应把 mpv 按在暂停")
	}
	if !waitMpvCommand(t, mpvCmds, "seek", "0.000", "absolute+exact") {
		t.Fatal("switchVideo 通知后应把 mpv 定位回 0 秒")
	}
	if !re.has("room:videoSwitched") {
		t.Fatal("应发出 room:videoSwitched 事件")
	}
	payload, _ := re.payload("room:videoSwitched")
	pm, _ := payload.(map[string]interface{})
	if pm["operator"] != "小红" || pm["file"] != "new.mkv" || pm["videoEpoch"] != 3 {
		t.Fatalf("room:videoSwitched 载荷不正确: %v", pm)
	}

	a.mu.Lock()
	gotEpoch, gotRefFile, gotConn, gotVoice := a.videoEpoch, a.refFile, a.connState, a.voiceToken
	a.mu.Unlock()
	if gotEpoch != 3 || gotRefFile != "new.mkv" {
		t.Fatalf("应记录新世代与参考文件名: epoch=%d refFile=%q", gotEpoch, gotRefFile)
	}
	if gotConn != "connected" || gotVoice == "" {
		t.Fatal("remote switchVideo 不应断开房间/语音连接")
	}
}

// TestSwitchVideoPathCancelledKeepsState：空路径（用户取消）不改变任何状态、不发任何消息。
func TestSwitchVideoPathCancelledKeepsState(t *testing.T) {
	a, re := newRecordingApp()
	p, mpvCmds := newFakePlayer(t)
	a.player = p
	a.videoName = "old.mkv"
	a.videoDur = 120
	a.fileSent = true

	sc, msgs := captureSyncClient(t)
	a.sync = sc
	a.connState = "connected"

	if err := a.switchVideoPath("   "); err != nil {
		t.Fatalf("取消不应返回错误: %v", err)
	}
	a.mu.Lock()
	name, dur, sent := a.videoName, a.videoDur, a.fileSent
	a.mu.Unlock()
	if name != "old.mkv" || dur != 120 || !sent {
		t.Fatalf("取消后状态不应改变: name=%q dur=%v sent=%v", name, dur, sent)
	}
	select {
	case raw := <-msgs:
		t.Fatalf("取消不应发送任何消息: %s", raw)
	case <-mpvCmds:
		t.Fatal("取消不应向 mpv 发送任何命令")
	case <-time.After(100 * time.Millisecond):
	}
	if re.has("player:loaded") || re.has("room:left") {
		t.Fatal("取消不应发 player:loaded / room:left")
	}
}
