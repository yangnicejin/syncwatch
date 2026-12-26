package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- Issue #16：房内换片（switchVideo / switch 指令）测试 ----------

// switchTestHashB 是测试中"别人已切换的新参考片源"的 Quick Hash 占位。
const switchTestHashB = "2222222222222222222222222222222222222222222222222222222222222222"

// switchTestCleanup 恢复换片测试会改动到的全局状态，避免影响后续测试。
func switchTestCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		resetVerifyState()
		resetLocalFileHash()
		filePath = ""
		myName = ""
		roomState.Store("paused")
		lastGoodPos.Store(0.0)
		lastReportedSeek.Store(0.0)
		progSeekUntil.Store(0)
		lastMemberState.Store("")
		helloRecv.Store(false)
		wsMu.Lock()
		ws = nil
		wsMu.Unlock()
	})
}

// setVerifyStateForTest 直接写入一份校验状态，便于精确构造 shouldInitiateSwitchVideo 场景。
func setVerifyStateForTest(t *testing.T, vs verifyStateSnapshot) {
	t.Helper()
	verifyMu.Lock()
	roomHost = vs.RoomHost
	verifyMode = vs.VerifyMode
	if verifyMode == "" {
		verifyMode = VerifyModeStrict
	}
	refFile = vs.RefFile
	refHash = vs.RefHash
	refDuration = vs.RefDuration
	refSize = vs.RefSize
	myFileMatch = vs.MyFileMatch
	videoEpoch = vs.VideoEpoch
	refSwitcher = vs.RefSwitcher
	mismatchedNames = append([]string(nil), vs.MismatchedNames...)
	switchPromptedEpoch = 0
	verifyMu.Unlock()
}

// writeSwitchTestFile 在临时目录写一个带指定内容的"视频"文件，返回完整路径。
func writeSwitchTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return p
}

// ---------- parseSwitchCommand ----------

func TestParseSwitchCommand(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		want  string
		isCmd bool
	}{
		{"普通裸路径", "switch D:\\movies\\ep02.mkv", `D:\movies\ep02.mkv`, true},
		{"双引号带空格路径", `switch "D:\movies\ep 02.mkv"`, `D:\movies\ep 02.mkv`, true},
		{"双引号带空格+首尾空白", "  SWITCH   \"D:\\my movies\\ep 02.mkv\"  ", `D:\my movies\ep 02.mkv`, true},
		{"小写关键字", `switch "D:\movies\ep 02.mkv"`, `D:\movies\ep 02.mkv`, true},
		{"裸路径含空格保留", "switch D:\\movies\\ep 02.mkv", `D:\movies\ep 02.mkv`, true},
		{"制表符分隔", "switch\t\"D:\\movies\\a b.mkv\"", `D:\movies\a b.mkv`, true},
		{"空路径（裸 switch）", "switch", "", false},
		{"空路径（空白）", "switch   ", "", false},
		{"空引号路径", `switch ""`, "", false},
		{"不是 switch 指令", "mode strict", "", false},
		{"前缀相似但不是 switch", "switcher D:\\movies\\ep02.mkv", "", false},
		{"空行", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseSwitchCommand(tc.in)
			if ok != tc.isCmd {
				t.Fatalf("parseSwitchCommand(%q) ok=%v, want %v (got path %q)", tc.in, ok, tc.isCmd, got)
			}
			if tc.isCmd && got != tc.want {
				t.Fatalf("parseSwitchCommand(%q) path=%q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// 引号路径解析后必须与磁盘上的真实路径一致（带空格的目录/文件名）。
	dir := t.TempDir()
	withSpace := filepath.Join(dir, "my movies", "ep 02.mkv")
	if err := os.MkdirAll(filepath.Dir(withSpace), 0o755); err != nil {
		t.Fatalf("创建带空格目录失败: %v", err)
	}
	if err := os.WriteFile(withSpace, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入带空格文件失败: %v", err)
	}
	got, ok := parseSwitchCommand(`switch "` + withSpace + `"`)
	if !ok || got != withSpace {
		t.Fatalf("带空格路径解析错误: got=%q ok=%v want=%q", got, ok, withSpace)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("解析出的带空格路径不可访问: %v", err)
	}
}

// ---------- shouldInitiateSwitchVideo ----------

func TestShouldInitiateSwitchVideoDecisionRule(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"

	base := verifyStateSnapshot{
		RoomHost:    "房主",
		VerifyMode:  VerifyModeStrict,
		RefFile:     "movie.mkv",
		RefHash:     testHashA,
		RefDuration: 120,
		RefSize:     1000,
		VideoEpoch:  1,
		RefSwitcher: "房主",
	}

	// 1) 自己 ok → 发起 switchVideo。
	vs := base
	vs.MyFileMatch = "ok"
	setVerifyStateForTest(t, vs)
	if !shouldInitiateSwitchVideo("小明") {
		t.Fatal("自己 fileMatch=ok 时应发起 switchVideo")
	}

	// 2) 自己 pending，房间有参考，且参考不是自己切换的 → 只发 fileInfo 对齐（false）。
	vs = base
	vs.MyFileMatch = "pending"
	vs.VideoEpoch = 2 // 别人换过片
	setVerifyStateForTest(t, vs)
	if shouldInitiateSwitchVideo("小明") {
		t.Fatal("自己 pending 且 refSwitcher 是别人时应只发 fileInfo 对齐（不发起 switchVideo）")
	}

	// 3) 自己 mismatch，房间有参考，且参考不是自己切换的 → 只发 fileInfo 对齐（false）。
	vs = base
	vs.MyFileMatch = "mismatch"
	setVerifyStateForTest(t, vs)
	if shouldInitiateSwitchVideo("小明") {
		t.Fatal("自己 mismatch 且 refSwitcher 是别人时应只发 fileInfo 对齐")
	}

	// 4) 自己就是 refSwitcher（即使 pending/mismatch）→ 发起 switchVideo（true）。
	vs = base
	vs.MyFileMatch = "pending"
	vs.RefSwitcher = "小明"
	setVerifyStateForTest(t, vs)
	if !shouldInitiateSwitchVideo("小明") {
		t.Fatal("自己就是 refSwitcher 时应发起 switchVideo")
	}
	vs = base
	vs.MyFileMatch = "mismatch"
	vs.RefSwitcher = "小明"
	setVerifyStateForTest(t, vs)
	if !shouldInitiateSwitchVideo("小明") {
		t.Fatal("自己就是 refSwitcher 且 mismatch 时应发起 switchVideo")
	}

	// 5) 房间还没有参考（refFile/refHash/refDuration 全空）→ 发起 switchVideo（true）。
	vs = verifyStateSnapshot{VerifyMode: VerifyModeStrict, MyFileMatch: "pending"}
	setVerifyStateForTest(t, vs)
	if !shouldInitiateSwitchVideo("小明") {
		t.Fatal("房间无参考片源时应发起 switchVideo")
	}

	// 6) 空 myName：refSwitcher 非空时仍按"参考不是自己切换的"处理。
	vs = base
	vs.MyFileMatch = "pending"
	setVerifyStateForTest(t, vs)
	if shouldInitiateSwitchVideo("") {
		t.Fatal("myName 为空且房间有别人的参考时应走 fileInfo 对齐")
	}
}

// updateVerifyStateFromMsg 必须记录 Issue #16 的 videoEpoch / refSwitcher。
func TestUpdateVerifyStateFromMsgIssue16Fields(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"

	vs := updateVerifyStateFromMsg(Msg{
		Type: "hello", Host: "房主", VerifyMode: "strict",
		RefFile: "ep01.mkv", RefHash: testHashA, RefDuration: 120, RefSize: 1000,
		VideoEpoch: 3, RefSwitcher: "房主",
		Members: []MemberInfo{
			{Name: "房主", State: "paused", FileMatch: "ok", VideoEpoch: 3, IsHost: true, Online: true},
			{Name: "小明", State: "paused", FileMatch: "pending", VideoEpoch: 2, Online: true},
		},
	})
	if vs.VideoEpoch != 3 || vs.RefSwitcher != "房主" {
		t.Fatalf("hello 应记录 videoEpoch=3/refSwitcher=房主: %+v", vs)
	}
	if vs.MyFileMatch != "pending" {
		t.Fatalf("hello 应记录自己的 fileMatch: %+v", vs)
	}

	// members 更新视频世代与切换者。
	vs = updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict",
		RefFile: "ep02.mkv", RefHash: testHashB, RefDuration: 240, RefSize: 2000,
		VideoEpoch: 4, RefSwitcher: "小红",
		Members: []MemberInfo{
			{Name: "小红", State: "paused", FileMatch: "ok", VideoEpoch: 4, Online: true},
			{Name: "小明", State: "paused", FileMatch: "pending", VideoEpoch: 3, Online: true},
		},
	})
	if vs.VideoEpoch != 4 || vs.RefSwitcher != "小红" {
		t.Fatalf("members 应更新 videoEpoch=4/refSwitcher=小红: %+v", vs)
	}
	if vs.MyFileMatch != "pending" || vs.RefHash != testHashB {
		t.Fatalf("members 应更新自己的 fileMatch 与参考: %+v", vs)
	}

	// 旧服务端不携带 videoEpoch/refSwitcher → 保持原值，不清空。
	vs = updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict",
		Members: []MemberInfo{{Name: "小明", State: "paused", FileMatch: "ok", Online: true}},
	})
	if vs.VideoEpoch != 4 || vs.RefSwitcher != "小红" {
		t.Fatalf("旧服务端不带字段时应保留原 videoEpoch/refSwitcher: %+v", vs)
	}

	// resetVerifyState 清空 Issue #16 字段。
	resetVerifyState()
	vs = getVerifyState()
	if vs.VideoEpoch != 0 || vs.RefSwitcher != "" {
		t.Fatalf("resetVerifyState 应清空 videoEpoch/refSwitcher: %+v", vs)
	}
}

// Msg / MemberInfo 的 Issue #16 JSON 字段（camelCase、空值省略）。
func TestMsgJSONIssue16Fields(t *testing.T) {
	sw, err := json.Marshal(Msg{Type: "switchVideo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashB})
	if err != nil {
		t.Fatalf("序列化 switchVideo 失败: %v", err)
	}
	var swMap map[string]interface{}
	if err := json.Unmarshal(sw, &swMap); err != nil {
		t.Fatalf("解析 switchVideo JSON 失败: %v", err)
	}
	if swMap["type"] != "switchVideo" || swMap["file"] != "ep02.mkv" || swMap["size"] != float64(2000) ||
		swMap["duration"] != float64(240) || swMap["fileHash"] != testHashB {
		t.Fatalf("switchVideo JSON 字段不符: %s", sw)
	}

	// 空的 videoEpoch / refSwitcher 必须省略（omitempty）。
	plain, _ := json.Marshal(Msg{Type: "sync", State: "paused"})
	if strings.Contains(string(plain), "videoEpoch") || strings.Contains(string(plain), "refSwitcher") {
		t.Fatalf("空 videoEpoch/refSwitcher 应省略: %s", plain)
	}

	// 反序列化 hello 的 Issue #16 字段与成员 videoEpoch。
	var m Msg
	if err := json.Unmarshal([]byte(`{"type":"hello","videoEpoch":2,"refSwitcher":"小明","members":[{"name":"小明","state":"paused","fileMatch":"ok","videoEpoch":2,"online":true}]}`), &m); err != nil {
		t.Fatalf("反序列化 hello 失败: %v", err)
	}
	if m.VideoEpoch != 2 || m.RefSwitcher != "小明" || len(m.Members) != 1 || m.Members[0].VideoEpoch != 2 {
		t.Fatalf("hello Issue #16 字段解析错误: %+v", m)
	}

	// 反序列化 sync{reason:"switchVideo"}。
	var s Msg
	if err := json.Unmarshal([]byte(`{"type":"sync","state":"paused","position":0,"reason":"switchVideo","operator":"房主","file":"ep02.mkv","videoEpoch":2}`), &s); err != nil {
		t.Fatalf("反序列化 sync 失败: %v", err)
	}
	if s.Reason != ReasonSwitchVideo || s.VideoEpoch != 2 || s.File != "ep02.mkv" || s.Operator != "房主" {
		t.Fatalf("sync switchVideo 字段解析错误: %+v", s)
	}
}

// ---------- 收到 sync{reason:"switchVideo"} ----------

// 别人的 switchVideo：本端必须暂停 mpv 并 seek 到 0（absolute），房间状态归 paused，
// 并打印醒目提示；整个过程不重连、不离开房间。
func TestIncomingSwitchVideoSyncPausesAndSeeksToZero(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	helloRecv.Store(true)
	roomState.Store("playing")
	lastGoodPos.Store(88.0)

	cmds, closeMpv := fakeMpv(t)
	defer closeMpv()

	handleSwitchVideoSync(Msg{
		Type: "sync", State: "paused", Position: 0, Operator: "房主",
		Reason: ReasonSwitchVideo, File: "ep02.mkv", VideoEpoch: 2,
	})

	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })
	waitCmd(t, cmds, "seek 0 absolute", func(args []string) bool {
		return len(args) >= 3 && args[0] == "seek" && args[1] == "0" && args[2] == "absolute"
	})

	if st, _ := roomState.Load().(string); st != "paused" {
		t.Fatalf("收到 switchVideo 后 roomState 应为 paused，得到 %q", st)
	}
	if pos, ok := lastGoodPos.Load().(float64); !ok || pos != 0 {
		t.Fatalf("收到 switchVideo 后 lastGoodPos 应归 0，得到 %v/%v", pos, ok)
	}
	// 抑制窗口必须已打开：紧随其后的 mpv pause/seek 事件不能被当成用户操作上报。
	if time.Now().UnixMilli() >= progSeekUntil.Load() {
		t.Fatal("收到 switchVideo 后应打开抑制回声窗口")
	}
	vs := getVerifyState()
	if vs.VideoEpoch != 2 || vs.RefSwitcher != "房主" || vs.RefFile != "ep02.mkv" || vs.MyFileMatch != "pending" {
		t.Fatalf("收到 switchVideo 后校验状态应更新为新世代/新参考: %+v", vs)
	}
}

// ---------- performSwitchVideo：fake mpv + 真实 WebSocket hub ----------

// newSwitchWSFixture 连一个真实 WebSocket 测试 hub（收集客户端发出的每条消息）。
func newSwitchWSFixture(t *testing.T) (msgs chan Msg, cleanup func()) {
	t.Helper()
	url, msgs, closeSrv := wsTestHub(t)
	c := dialTestWS(t, url)
	return msgs, func() {
		wsMu.Lock()
		if ws == c {
			ws = nil
		}
		wsMu.Unlock()
		_ = c.Close()
		closeSrv()
	}
}

// waitWSMsg 在 2 秒内等待满足 pred 的 WebSocket 消息。
func waitWSMsg(t *testing.T, msgs chan Msg, desc string, pred func(Msg) bool) Msg {
	t.Helper()
	return waitWSMsgTimeout(t, msgs, 2*time.Second, desc, pred)
}

// waitWSMsgTimeout 在指定超时内等待满足 pred 的 WebSocket 消息。
func waitWSMsgTimeout(t *testing.T, msgs chan Msg, timeout time.Duration, desc string, pred func(Msg) bool) Msg {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case m := <-msgs:
			if pred(m) {
				return m
			}
			t.Logf("收到其它 WS 消息（等待 %s）: %+v", desc, m)
		case <-deadline:
			t.Fatalf("超时：未等到 WS 消息 %s", desc)
		}
	}
}

// 自己 ok → performSwitchVideo 必须通过已有 mpv IPC 发 loadfile <path> replace + pause=true，
// 并通过现有 WS 发 switchVideo（带 file/size/duration/fileHash），全程不关闭/不重连 WS。
func TestPerformSwitchVideoInitiateSendsLoadfileAndSwitchVideo(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	helloRecv.Store(true)
	roomState.Store("playing")
	lastGoodPos.Store(50.0)

	msgs, closeWS := newSwitchWSFixture(t)
	defer closeWS()
	cmds, closeMpv := fakeMpv(t)
	defer closeMpv()

	setVerifyStateForTest(t, verifyStateSnapshot{
		RoomHost: "房主", VerifyMode: VerifyModeStrict, RefFile: "ep01.mkv", RefHash: testHashA,
		RefDuration: 120, RefSize: 1000, MyFileMatch: "ok", VideoEpoch: 1, RefSwitcher: "房主",
	})
	filePath = "ep01.mkv"
	setLocalFileHash(testHashA, 1000)

	dir := t.TempDir()
	newPath := writeSwitchTestFile(t, dir, "ep02.mkv", []byte("new episode contents"))
	wantHash, wantSize, err := computeQuickHashFile(newPath)
	if err != nil {
		t.Fatalf("计算新文件 Quick Hash 失败: %v", err)
	}

	res, err := performSwitchVideo(newPath)
	if err != nil {
		t.Fatalf("performSwitchVideo 返回错误: %v", err)
	}
	if !res.Initiated || res.File != "ep02.mkv" || res.Size != wantSize || res.FileHash != wantHash {
		t.Fatalf("performSwitchVideo 结果不符: %+v", res)
	}

	// 1) mpv 必须收到 loadfile <path> replace，且随后立刻 pause=true（不重启 mpv）。
	waitCmd(t, cmds, "loadfile ep02.mkv replace", func(args []string) bool {
		return len(args) >= 3 && args[0] == "loadfile" && args[1] == newPath && args[2] == "replace"
	})
	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })

	// 2) WS 上必须收到 switchVideo；且连接仍是同一个（未关闭/未重连）。
	m := waitWSMsg(t, msgs, "switchVideo", func(m Msg) bool { return m.Type == "switchVideo" })
	if m.File != "ep02.mkv" || m.Size != wantSize || m.FileHash != wantHash {
		t.Fatalf("switchVideo 载荷不符: %+v", m)
	}
	wsMu.Lock()
	curWS := ws
	wsMu.Unlock()
	if curWS == nil {
		t.Fatal("switchVideo 后 WS 连接不应被清空（不能离开房间/重连）")
	}
	// 同一连接还能继续发消息（ping 式验证 sendMsg 走的是原连接）。
	sendMsg(Msg{Type: "memberState", State: "paused"})
	waitWSMsg(t, msgs, "切换后同一连接上的 memberState", func(m Msg) bool {
		return m.Type == "memberState" && m.State == "paused"
	})

	// 3) 本地状态同步更新：filePath/hash/size/roomState/lastGoodPos。
	fileStateMu.Lock()
	gotPath, gotHash, gotSize := filePath, localHash(), localFileSize.Load()
	fileStateMu.Unlock()
	if gotPath != newPath || gotHash != wantHash || gotSize != wantSize {
		t.Fatalf("本地文件状态未更新: path=%q hash=%q size=%d", gotPath, gotHash, gotSize)
	}
	if st, _ := roomState.Load().(string); st != "paused" {
		t.Fatalf("换片后 roomState 应为 paused，得到 %q", st)
	}
	if pos, ok := lastGoodPos.Load().(float64); !ok || pos != 0 {
		t.Fatalf("换片后 lastGoodPos 应归 0，得到 %v/%v", pos, ok)
	}
}

// 自己 pending（房间已有别人切换的参考）→ performSwitchVideo 只发 fileInfo 对齐，绝不发 switchVideo。
func TestPerformSwitchVideoAlignSendsFileInfoNotSwitchVideo(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	helloRecv.Store(true)
	roomState.Store("paused")

	msgs, closeWS := newSwitchWSFixture(t)
	defer closeWS()
	cmds, closeMpv := fakeMpv(t)
	defer closeMpv()

	// 房间已被房主换片：自己 pending，refSwitcher=房主，世代 2。
	setVerifyStateForTest(t, verifyStateSnapshot{
		RoomHost: "房主", VerifyMode: VerifyModeStrict, RefFile: "ep02.mkv", RefHash: switchTestHashB,
		RefDuration: 240, RefSize: 2000, MyFileMatch: "pending", VideoEpoch: 2, RefSwitcher: "房主",
	})

	dir := t.TempDir()
	newPath := writeSwitchTestFile(t, dir, "ep02.mkv", []byte("episode 2 contents"))
	wantHash, wantSize, err := computeQuickHashFile(newPath)
	if err != nil {
		t.Fatalf("计算新文件 Quick Hash 失败: %v", err)
	}

	res, err := performSwitchVideo(newPath)
	if err != nil {
		t.Fatalf("performSwitchVideo 返回错误: %v", err)
	}
	if res.Initiated {
		t.Fatal("自己 pending 且 refSwitcher 是别人时不应发起 switchVideo")
	}

	// mpv 仍必须 loadfile + pause=true。
	waitCmd(t, cmds, "loadfile ep02.mkv replace", func(args []string) bool {
		return len(args) >= 3 && args[0] == "loadfile" && args[1] == newPath && args[2] == "replace"
	})
	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })

	m := waitWSMsg(t, msgs, "fileInfo", func(m Msg) bool { return m.Type == "fileInfo" })
	if m.File != "ep02.mkv" || m.Size != wantSize || m.FileHash != wantHash {
		t.Fatalf("对齐 fileInfo 载荷不符: %+v", m)
	}
	// 绝不能再发 switchVideo（那会再次递增 videoEpoch 把别人打成 pending）。
	deadline := time.After(400 * time.Millisecond)
	for {
		select {
		case other := <-msgs:
			if other.Type == "switchVideo" {
				t.Fatalf("对齐场景不应发送 switchVideo: %+v", other)
			}
		case <-deadline:
			return
		}
	}
}

// 路径校验：空路径 / 不存在 / 目录 / 非 switch 指令都不得触碰 mpv 或 WS。
func TestPerformSwitchVideoRejectsInvalidPaths(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	msgs, closeWS := newSwitchWSFixture(t)
	defer closeWS()
	cmds, closeMpv := fakeMpv(t)
	defer closeMpv()

	dir := t.TempDir()
	sub := filepath.Join(dir, "folder")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	for _, p := range []string{"", "   ", filepath.Join(dir, "missing.mkv"), sub} {
		if _, err := performSwitchVideo(p); err == nil {
			t.Fatalf("performSwitchVideo(%q) 应返回错误", p)
		}
	}
	select {
	case args := <-cmds:
		t.Fatalf("路径非法时不应向 mpv 发命令: %v", args)
	case m := <-msgs:
		t.Fatalf("路径非法时不应发送 WS 消息: %+v", m)
	case <-time.After(200 * time.Millisecond):
	}
}

// applySwitchCommand / handleStdinLine 的用法提示与 switch 指令分发（不崩溃；ws=nil 时安全）。
func TestApplySwitchCommandDispatch(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	ws = nil

	dir := t.TempDir()
	p := writeSwitchTestFile(t, dir, "ep 02.mkv", []byte("x"))
	// 裸 switch / 非法路径：只打提示/错误，不 panic；ws=nil 时 sendMsg 安全忽略。
	applySwitchCommand("switch")
	applySwitchCommand(`switch "` + filepath.Join(dir, "nope.mkv") + `"`)
	applySwitchCommand(`switch "` + p + `"`)
	// 非 switch 指令交给 mode 处理器，不误触发换片。
	handleStdinLine("mode strict")
	handleStdinLine("hello world")
}

// fakeMpvWithDuration 与 fakeMpv 相同，但 duration 属性的返回值由 durFn 控制（模拟 mpv 探测新文件时长）：
// 返回 (0,false) 时 get_property duration 返回 null，模拟"时长尚未读出"。
// 与 fakeMpv 不同，这里会启动 readLoop，让 get_property 请求真的收到响应（否则每次查询都要等 2s 超时）。
func fakeMpvWithDuration(t *testing.T, durFn func() (float64, bool)) (cmds chan []string, closeFn func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	c := &MpvClient{
		conn:    clientConn,
		pending: map[int]chan json.RawMessage{},
		events:  make(chan mpvEvent, 64),
	}
	mpv = c
	go c.readLoop()
	go c.eventLoop()
	cmds = make(chan []string, 64)
	var loadedPath atomic.Value // string
	loadedPath.Store("")

	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(serverConn)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			var req struct {
				Command   []interface{} `json:"command"`
				RequestID int           `json:"request_id"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			var args []string
			for _, a := range req.Command {
				switch v := a.(type) {
				case string:
					args = append(args, v)
				case bool:
					if v {
						args = append(args, "true")
					} else {
						args = append(args, "false")
					}
				case float64:
					args = append(args, strconv.FormatFloat(v, 'f', -1, 64))
				default:
					args = append(args, "")
				}
			}
			if len(args) >= 2 && args[0] == "loadfile" {
				loadedPath.Store(args[1])
			}
			if len(args) >= 2 && args[0] == "get_property" && req.RequestID != 0 {
				var data interface{} = nil
				switch args[1] {
				case "time-pos":
					data = 100.0
				case "speed":
					data = 1.0
				case "pause":
					data = true
				case "path":
					if p, _ := loadedPath.Load().(string); p != "" {
						data = p
					}
				case "duration":
					if d, ok := durFn(); ok {
						data = d
					}
				}
				resp, _ := json.Marshal(map[string]interface{}{"request_id": req.RequestID, "data": data, "error": "success"})
				go serverConn.Write(append(resp, '\n'))
				continue
			}
			select {
			case cmds <- args:
			default:
			}
		}
	}()

	closeFn = func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("fake mpv 未退出")
		}
		mpv = nil
	}
	return cmds, closeFn
}

// waitForNewFileDurationOf 不能在 mpv 还停留在旧文件时把旧时长当成新片源时长：
// fakeMpvWithDuration 会为 loadfile 记录 path；只有在 path 等于新文件且 duration>0 时才返回。
func TestWaitForNewFileDurationIgnoresOldFile(t *testing.T) {
	switchTestCleanup(t)
	// 先"加载"旧文件，让 fake 的 path 指向旧文件，duration 固定 120。
	oldPath := filepath.Join(t.TempDir(), "old.mkv")
	_, closeMpv := fakeMpvWithDuration(t, func() (float64, bool) { return 120.0, true })
	defer closeMpv()
	if mpv == nil {
		t.Fatal("fakeMpvWithDuration 应设置全局 mpv")
	}
	_ = mpv.cmd("loadfile", oldPath, "replace")
	// 等待 mpv 记录 path。
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if p := mpv.getString("path"); p == oldPath {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 查询新文件（尚未 loadfile）→ 必须返回 0，而不是旧文件的 120。
	newPath := filepath.Join(t.TempDir(), "new.mkv")
	if dur := waitForNewFileDurationOf(mpv, newPath, 300*time.Millisecond); dur != 0 {
		t.Fatalf("path 未切到新文件时不应返回旧文件时长，得到 %v", dur)
	}
	// 真正 loadfile 新文件后 → 返回 120（fake 固定时长）。
	_ = mpv.cmd("loadfile", newPath, "replace")
	if dur := waitForNewFileDurationOf(mpv, newPath, 1500*time.Millisecond); dur != 120 {
		t.Fatalf("切换到新文件后应返回其时长 120，得到 %v", dur)
	}
}

// 换片后 mpv 的 duration 迟到：先发 duration=0 的 switchVideo，读出后自动补发 fileInfo 补齐时长。
func TestPerformSwitchVideoFollowUpFileInfoWhenDurationArrivesLate(t *testing.T) {
	switchTestCleanup(t)
	myName = "小明"
	helloRecv.Store(true)
	roomState.Store("playing")

	msgs, closeWS := newSwitchWSFixture(t)
	defer closeWS()

	// 可控 fake mpv：duration 在 1.5s 前一直读不到（> performSwitchVideo 的 1.2s 等待窗口），
	// 之后返回 240.0 —— 强制走"先 duration=0 上报，读出后补 fileInfo"的分支。
	var durVal atomic.Value // float64，未设置前视为"读不到"
	ready := make(chan struct{})
	_, closeMpv := fakeMpvWithDuration(t, func() (float64, bool) {
		select {
		case <-ready:
			d, _ := durVal.Load().(float64)
			return d, d > 0
		default:
			return 0, false
		}
	})
	defer closeMpv()
	go func() {
		time.Sleep(1500 * time.Millisecond)
		durVal.Store(240.0)
		close(ready)
	}()

	setVerifyStateForTest(t, verifyStateSnapshot{
		RoomHost: "房主", VerifyMode: VerifyModeStrict, RefFile: "ep01.mkv", RefHash: testHashA,
		RefDuration: 120, RefSize: 1000, MyFileMatch: "ok", VideoEpoch: 1, RefSwitcher: "房主",
	})

	dir := t.TempDir()
	newPath := writeSwitchTestFile(t, dir, "ep03.mkv", []byte("episode 3 contents"))
	wantHash, wantSize, err := computeQuickHashFile(newPath)
	if err != nil {
		t.Fatalf("计算新文件 Quick Hash 失败: %v", err)
	}

	res, err := performSwitchVideo(newPath)
	if err != nil {
		t.Fatalf("performSwitchVideo 返回错误: %v", err)
	}
	if !res.Initiated || res.DurationReady || res.Duration != 0 {
		t.Fatalf("duration 未读出时应发起 switchVideo 且 DurationReady=false: %+v", res)
	}

	// 立刻发出的 switchVideo 带 file/size/hash、duration=0。
	m := waitWSMsg(t, msgs, "switchVideo", func(m Msg) bool { return m.Type == "switchVideo" })
	if m.File != "ep03.mkv" || m.FileHash != wantHash || m.Size != wantSize || m.Duration != 0 {
		t.Fatalf("switchVideo 载荷不符: %+v", m)
	}

	// 时长读出后应自动补发 fileInfo（duration=240）。
	// 补报发生在 duration 读出（1.5s）之后，给足等待时间。
	fi := waitWSMsgTimeout(t, msgs, 4*time.Second, "补报 fileInfo", func(m Msg) bool {
		return m.Type == "fileInfo" && m.File == "ep03.mkv"
	})
	if fi.Duration != 240 || fi.FileHash != wantHash || fi.Size != wantSize {
		t.Fatalf("补报 fileInfo 应携带 duration=240 与新片源信息: %+v", fi)
	}
}
