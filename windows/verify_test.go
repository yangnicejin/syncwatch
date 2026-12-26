package main

import (
	"bufio"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------- Issue #18：校验状态 / 双拦截 / 房主模式切换 测试 ----------

const (
	testHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// debugFakeMpv 置 true 时打印假 mpv 收到的原始命令（排查用）。
var debugFakeMpv = false

// fakeMpv 起一个假 mpv IPC 服务器：记录收到的命令（ok 通道），并响应 get_property 请求。
// 返回 (发送命令通道, 关闭函数)。
func fakeMpv(t *testing.T) (cmds chan []string, closeFn func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	c := &MpvClient{
		conn:    clientConn,
		pending: map[int]chan json.RawMessage{},
		events:  make(chan mpvEvent, 64),
	}
	mpv = c
	cmds = make(chan []string, 64)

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
			if debugFakeMpv {
				t.Logf("fake mpv <- %s", sc.Bytes())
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
			if len(args) >= 2 && args[0] == "get_property" && req.RequestID != 0 {
				// 假 mpv：time-pos=100，speed=1.0，pause=false（用户已取消暂停），其余返回 null。
				var data interface{} = nil
				switch args[1] {
				case "time-pos":
					data = 100.0
				case "speed":
					data = 1.0
				case "pause":
					data = false
				}
				resp, _ := json.Marshal(map[string]interface{}{"request_id": req.RequestID, "data": data, "error": "success"})
				// net.Pipe 是同步管道：响应必须异步写，否则会与客户端写命令互相等待。
				go serverConn.Write(append(resp, '\n'))
				continue
			}
			if debugFakeMpv {
				t.Logf("fake mpv -> cmds: %v (len=%d)", args, len(args))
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

// expectNoPauseCmd 确认 300ms 内没有收到 set_property pause false（未 unpause）。
func expectNoUnpauseCmd(t *testing.T, cmds chan []string) {
	t.Helper()
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case args := <-cmds:
			if len(args) >= 3 && args[0] == "set_property" && args[1] == "pause" && args[2] == "false" {
				t.Fatalf("不应收到 unpause 命令: %v", args)
			}
		case <-deadline:
			return
		}
	}
}

// waitCmd 在 1.5 秒内等待满足 pred 的 mpv 命令；收到其它命令则打印调试信息后继续等。
func waitCmd(t *testing.T, cmds chan []string, desc string, pred func(args []string) bool) {
	t.Helper()
	deadline := time.After(1500 * time.Millisecond)
	for {
		select {
		case args := <-cmds:
			if pred(args) {
				return
			}
			t.Logf("收到其它 mpv 命令（等待 %s）: %v", desc, args)
		case <-deadline:
			t.Fatalf("超时：未等到 mpv 命令 %s", desc)
		}
	}
}

// isSetPause 判断命令是否为 set_property pause <val>。
func isSetPause(args []string, val string) bool {
	return len(args) >= 3 && args[0] == "set_property" && args[1] == "pause" && args[2] == val
}

// isSetProperty 判断命令是否为 set_property <prop> <val>。
func isSetProperty(args []string, prop, val string) bool {
	return len(args) >= 3 && args[0] == "set_property" && args[1] == prop && args[2] == val
}

// ---------- 校验状态更新 ----------

func TestUpdateVerifyStateFromHelloAndMembers(t *testing.T) {
	resetVerifyState()
	myName = "小明"

	// hello：携带 host / verifyMode / 参考片源 / 成员 fileMatch。
	vs := updateVerifyStateFromMsg(Msg{
		Type: "hello", Room: "ROOM01", Host: "房主", VerifyMode: "strict",
		RefFile: "movie.mkv", RefSize: 1000, RefDuration: 120, RefHash: testHashA,
		Members: []MemberInfo{
			{Name: "房主", State: "paused", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小明", State: "paused", FileMatch: "ok", Online: true},
		},
	})
	if vs.RoomHost != "房主" || vs.VerifyMode != "strict" || vs.RefHash != testHashA || vs.RefDuration != 120 {
		t.Fatalf("hello 校验状态错误: %+v", vs)
	}
	if vs.MyFileMatch != "ok" || len(vs.MismatchedNames) != 0 || vs.blocksPlay() {
		t.Fatalf("全员 ok 时不应拦截: %+v", vs)
	}

	// members：某成员 mismatch → mismatchedNames 包含它，blocksPlay 为 true。
	vs = updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "paused", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小红", State: "paused", FileMatch: "mismatch", Online: true},
			{Name: "小明", State: "paused", FileMatch: "ok", Online: true},
		},
	})
	if !vs.blocksPlay() || len(vs.MismatchedNames) != 1 || vs.MismatchedNames[0] != "小红" {
		t.Fatalf("应识别不一致成员小红: %+v", vs)
	}

	// 自己 mismatch → MyFileMatch 为 mismatch。
	vs = updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "lenient", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "paused", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小明", State: "paused", FileMatch: "mismatch", Online: true},
		},
	})
	if vs.MyFileMatch != "mismatch" || vs.VerifyMode != "lenient" {
		t.Fatalf("lenient 下自己 mismatch 状态错误: %+v", vs)
	}
	if got := vs.mismatchWarningText(); !strings.Contains(got, "仅校验时长") || !strings.Contains(got, "小明") {
		t.Fatalf("警告文案应包含模式与成员名: %q", got)
	}

	// 房间无参考（ref 全空）→ blocksPlay false（旧房间/旧行为不拦截）。
	resetVerifyState()
	vs = updateVerifyStateFromMsg(Msg{
		Type: "hello", Host: "房主", VerifyMode: "strict",
		Members: []MemberInfo{
			{Name: "小明", State: "paused", FileMatch: "pending", Online: true},
		},
	})
	if vs.hasRef() || vs.blocksPlay() {
		t.Fatalf("无参考片源时不应拦截: %+v", vs)
	}
	if vs.MyFileMatch != "pending" {
		t.Fatalf("未上报时应为 pending，得到 %q", vs.MyFileMatch)
	}
}

// ---------- 本地播放拦截（写锁拦截） ----------

func TestLocalPlayInterceptedWhenAnyMemberMismatched(t *testing.T) {
	resetVerifyState()
	resetLocalFileHash()
	myName = "小明"
	helloRecv.Store(true)
	roomState.Store("paused")
	lastMemberState.Store("paused")
	lastGoodPos.Store(100.0)
	lastGoodRate.Store(1.0)

	// 接一个真实 WebSocket 收集服务端，用来断言"绝不发送 play"。
	url, sent, closeSrv := wsTestHub(t)
	defer closeSrv()
	conn := dialTestWS(t, url)
	defer func() {
		wsMu.Lock()
		ws = nil
		wsMu.Unlock()
		_ = conn.Close()
	}()

	cmds, closeFn := fakeMpv(t)
	defer closeFn()

	// 房间有参考，小红 fileMatch=mismatch，自己 ok → 禁止本地播放。
	updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "paused", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小红", State: "paused", FileMatch: "mismatch", Online: true},
			{Name: "小明", State: "paused", FileMatch: "ok", Online: true},
		},
	})

	// 模拟用户点播放：mpv 发出 pause=false 属性变化。
	handlePropertyChange(1, "pause", json.RawMessage("false"))

	// 必须把 mpv 弹回暂停，且绝不发送 play。
	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })
	expectNoUnpauseCmd(t, cmds)
	if st, _ := roomState.Load().(string); st != "paused" {
		t.Fatalf("拦截后 roomState 应为 paused，得到 %q", st)
	}
	if st, _ := lastMemberState.Load().(string); st == "playing" {
		t.Fatal("拦截后不应上报 playing 成员状态")
	}
	// 断言没有任何 play 消息发出（允许 memberState 等其它消息）。
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case m := <-sent:
			if m.Type == "play" {
				t.Fatalf("片源不一致时不应发送 play: %+v", m)
			}
		case <-deadline:
			return
		}
	}
}

// 全员 ok 时本地播放应正常放行（发 play）。
func TestLocalPlayAllowedWhenAllOk(t *testing.T) {
	resetVerifyState()
	resetLocalFileHash()
	myName = "小明"
	ws = nil
	helloRecv.Store(true)
	roomState.Store("paused")
	lastMemberState.Store("paused")

	cmds, closeFn := fakeMpv(t)
	defer closeFn()

	updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "小明", State: "paused", FileMatch: "ok", Online: true},
		},
	})
	handlePropertyChange(1, "pause", json.RawMessage("false"))
	// 放行后 roomState 应变为 playing（无 ws 时 sendMsg 安全忽略）。
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st, _ := roomState.Load().(string); st == "playing" {
			// 不应收到 pause=true 拦截命令。
			select {
			case args := <-cmds:
				if isSetProperty(args, "pause", "true") {
					t.Fatalf("全员 ok 时不应拦截: %v", args)
				}
			case <-time.After(150 * time.Millisecond):
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("全员 ok 时本地播放应放行（roomState=playing）")
}

// ---------- 远端播放拦截（读锁拦截） ----------

func TestApplyRemoteStateRefusesPlayWhenSelfMismatch(t *testing.T) {
	resetVerifyState()
	resetLocalFileHash()
	myName = "小明"
	ws = nil
	roomState.Store("paused")
	lastMemberState.Store("paused")

	cmds, closeFn := fakeMpv(t)
	defer closeFn()

	// 自己的 fileMatch != ok → 远端 playing 不应 unpause。
	updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "playing", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小明", State: "paused", FileMatch: "mismatch", Online: true},
		},
	})
	applyRemoteState("playing", 100, 1.0, "房主操作")

	// 必须收到 pause=true 且绝不收到 pause=false（拒绝 unpause）。
	seePauseTrue := false
	deadline := time.After(1500 * time.Millisecond)
	for !seePauseTrue {
		select {
		case args := <-cmds:
			if isSetPause(args, "false") {
				t.Fatalf("不应收到 unpause 命令: %v", args)
			}
			if isSetPause(args, "true") {
				seePauseTrue = true
			}
		case <-deadline:
			t.Fatal("拒绝跟随后应收到 set_property pause true")
		}
	}
	if st, _ := roomState.Load().(string); st != "paused" {
		t.Fatalf("拒绝跟随播放后 roomState 应为 paused，得到 %q", st)
	}
}

// 自己 ok 且全员 ok 时，远端 playing 应正常跟随（unpause）。
func TestApplyRemoteStateFollowsPlayWhenSelfOk(t *testing.T) {
	resetVerifyState()
	resetLocalFileHash()
	myName = "小明"
	ws = nil
	roomState.Store("paused")
	lastMemberState.Store("paused")

	cmds, closeFn := fakeMpv(t)
	defer closeFn()

	updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "playing", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小明", State: "paused", FileMatch: "ok", Online: true},
		},
	})
	applyRemoteState("playing", 100, 1.0, "房主操作")

	waitCmd(t, cmds, "set_property pause false", func(args []string) bool { return isSetPause(args, "false") })
}

// ---------- 错误 / 同步消息处理 ----------

func TestParseVerifyModeCommand(t *testing.T) {
	resetVerifyState()
	myName = "小明"

	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"mode strict", "strict", true},
		{"mode lenient", "lenient", true},
		{"MODE LENIENT", "lenient", true},
		{"  mode   strict  ", "strict", true},
		{"", "", false},
		{"hello", "", false},
		{"mode bogus", "", false},
	}
	for _, tc := range cases {
		got, ok := parseVerifyModeCommand(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseVerifyModeCommand(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	// 默认 strict 下裸 "mode" 切换为 lenient；lenient 下裸 "mode" 切回 strict。
	resetVerifyState()
	myName = "小明"
	if got, ok := parseVerifyModeCommand("mode"); !ok || got != "lenient" {
		t.Fatalf("strict 下裸 mode 应切为 lenient，得到 (%q, %v)", got, ok)
	}
	resetVerifyState()
	updateVerifyStateFromMsg(Msg{Type: "hello", Host: "房主", VerifyMode: "lenient"})
	if got, ok := parseVerifyModeCommand("mode"); !ok || got != "strict" {
		t.Fatalf("lenient 下裸 mode 应切回 strict，得到 (%q, %v)", got, ok)
	}

	// 非法模式规范化。
	if normalizeVerifyMode("") != "strict" || normalizeVerifyMode("lenient") != "lenient" || normalizeVerifyMode("bogus") != "" {
		t.Fatal("normalizeVerifyMode 行为不符")
	}
}

func TestApplyVerifyModeCommandHostOnly(t *testing.T) {
	resetVerifyState()
	ws = nil
	myName = "小明"

	// 非房主：不发送 roomConfig（ws=nil 时 sendMsg 无害，但这里只验证状态不变、不崩溃）。
	updateVerifyStateFromMsg(Msg{Type: "hello", Host: "房主", VerifyMode: "strict"})
	applyVerifyModeCommand("mode lenient")
	if vs := getVerifyState(); vs.VerifyMode != "strict" {
		t.Fatalf("非房主不应改变本地记录的校验模式: %q", vs.VerifyMode)
	}

	// 房主：发送 roomConfig（ws=nil 时 sendMsg 安全返回）。
	myName = "房主"
	applyVerifyModeCommand("mode lenient")
	// 本地模式由服务端广播 members 更新，这里只验证不崩溃。
}

func TestHandleFileMismatchSyncAndServerError(t *testing.T) {
	resetVerifyState()
	myName = "小明"
	ws = nil
	roomState.Store("playing")

	cmds, closeFn := fakeMpv(t)
	defer closeFn()

	updateVerifyStateFromMsg(Msg{
		Type: "members", Host: "房主", VerifyMode: "strict", RefFile: "movie.mkv", RefHash: testHashA, RefDuration: 120,
		Members: []MemberInfo{
			{Name: "房主", State: "playing", FileMatch: "ok", IsHost: true, Online: true},
			{Name: "小红", State: "playing", FileMatch: "mismatch", Online: true},
			{Name: "小明", State: "playing", FileMatch: "ok", Online: true},
		},
	})

	// sync{state:"paused", reason:"fileMismatch"} → 本地必须保持暂停。
	handleFileMismatchSync(Msg{Type: "sync", State: "paused", Reason: "fileMismatch", Operator: "小红"})
	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })

	// error{code:"FILE_MISMATCH"} → 不崩溃，并把 mpv 置回暂停。
	// 先清掉可能的旧命令，再确认收到新的 pause=true。
	handleServerError(Msg{Type: "error", Code: CodeFileMismatch, Error: "片源校验未通过，无法播放（当前模式：严格校验）"})
	waitCmd(t, cmds, "set_property pause true", func(args []string) bool { return isSetPause(args, "true") })

	// error{code:"HOST_ONLY"} → 不崩溃、不 panic。
	handleServerError(Msg{Type: "error", Code: CodeHostOnly, Error: "只有房主可以修改校验模式"})
}

func TestOnlineMismatchedAndFindSelfMatch(t *testing.T) {
	ms := []MemberInfo{
		{Name: "A", FileMatch: "ok", Online: true, IsHost: true},
		{Name: "B", FileMatch: "mismatch", Online: true},
		{Name: "C", FileMatch: "pending", Online: true},
		{Name: "D", FileMatch: "mismatch", Online: false}, // 离线不算
	}
	bad := onlineMismatched(ms)
	if len(bad) != 2 || bad[0] != "B" || bad[1] != "C" {
		t.Fatalf("onlineMismatched = %v, want [B C]", bad)
	}
	if m, ok := findSelfMatch(ms); ok {
		t.Fatalf("myName=%q 不应在列表中找到，得到 %q", myName, m)
	}
	myName = "C"
	if m, ok := findSelfMatch(ms); !ok || m != "pending" {
		t.Fatalf("findSelfMatch = (%q, %v), want (pending, true)", m, ok)
	}
	myName = ""
}

func TestFileMatchLabel(t *testing.T) {
	cases := map[string]string{"ok": "一致", "mismatch": "不一致", "pending": "待校验", "": "待校验"}
	for in, want := range cases {
		if got := fileMatchLabel(in); got != want {
			t.Fatalf("fileMatchLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// namesOf 应带房主徽标与片源一致性标签。
func TestNamesOfWithBadges(t *testing.T) {
	got := namesOf([]MemberInfo{
		{Name: "A", State: "playing", FileMatch: "ok", IsHost: true, Online: true},
		{Name: "B", State: "paused", FileMatch: "mismatch", Online: true},
		{Name: "C", State: "paused", FileMatch: "pending", Online: true},
	})
	want := "A(playing)[房主][一致]、B(paused)[不一致]、C(paused)[待校验]"
	if got != want {
		t.Fatalf("namesOf = %q, want %q", got, want)
	}
}

// Msg JSON 序列化：fileInfo 必含 file/size/duration/fileHash；roomConfig 含 verifyMode。
func TestMsgJSONIssue18Fields(t *testing.T) {
	fi, _ := json.Marshal(Msg{Type: "fileInfo", File: "movie.mkv", Size: 123, Duration: 12.3, FileHash: testHashA})
	var fiMap map[string]interface{}
	if err := json.Unmarshal(fi, &fiMap); err != nil {
		t.Fatalf("fileInfo JSON 无法解析: %v", err)
	}
	if fiMap["type"] != "fileInfo" || fiMap["file"] != "movie.mkv" || fiMap["size"] != float64(123) || fiMap["duration"] != 12.3 || fiMap["fileHash"] != testHashA {
		t.Fatalf("fileInfo JSON 字段不符: %s", fi)
	}
	rc, _ := json.Marshal(Msg{Type: "roomConfig", VerifyMode: "lenient"})
	if string(rc) != `{"type":"roomConfig","verifyMode":"lenient"}` {
		t.Fatalf("roomConfig JSON = %s", rc)
	}
	// 反序列化 hello 的 Issue #18 字段。
	var m Msg
	if err := json.Unmarshal([]byte(`{"type":"hello","host":"A","verifyMode":"strict","refFile":"a.mkv","refSize":10,"refDuration":12.5,"refHash":"`+testHashA+`","members":[{"name":"A","state":"paused","size":10,"fileHash":"`+testHashA+`","fileMatch":"ok","isHost":true,"online":true}],"code":"","reason":""}`), &m); err != nil {
		t.Fatalf("反序列化 hello 失败: %v", err)
	}
	if m.Host != "A" || m.VerifyMode != "strict" || m.RefHash != testHashA || len(m.Members) != 1 || m.Members[0].FileMatch != "ok" || !m.Members[0].IsHost {
		t.Fatalf("hello 字段解析错误: %+v", m)
	}
	// error / sync 字段。
	var e Msg
	json.Unmarshal([]byte(`{"type":"error","error":"x","code":"FILE_MISMATCH"}`), &e)
	if e.Code != CodeFileMismatch {
		t.Fatalf("error code 解析错误: %+v", e)
	}
	var s Msg
	json.Unmarshal([]byte(`{"type":"sync","state":"paused","reason":"fileMismatch"}`), &s)
	if s.Reason != "fileMismatch" {
		t.Fatalf("sync reason 解析错误: %+v", s)
	}
}
