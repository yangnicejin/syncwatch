//go:build windows

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Issue #17：自定义房间名（中文/英文/数字，最多 6 个 Unicode 字符）与显式 create/join。
// 这里守住的都是"纯逻辑、但错了就非常致命"的点：
//  1) 房间名规范化（去空白 + ASCII 转大写，汉字不动）与校验规则和服务端完全一致；
//  2) 首次 join 携带 action，成功 hello 之后自动重连必须发空 action（否则 create 重连会撞
//     "room already exists" 再也回不来）；
//  3) joinError 把服务端原文透传/翻译给界面；
//  4) CreateRoom / JoinRoom 的入参校验与 action 传递。

func TestNormalizeRoomCode(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"abc", "ABC"},
		{"  Ab3  ", "AB3"},
		{"电影", "电影"},
		{"电影a1", "电影A1"},
		{"电影 室", "电影 室"}, // 中间空格不删，留给校验拒绝
		{"ｓｙｃ", "ｓｙｃ"},   // 全角字母不是 ASCII，不转
	}
	for _, c := range cases {
		if got := normalizeRoomCode(c.in); got != c.want {
			t.Errorf("normalizeRoomCode(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestValidateRoomCode(t *testing.T) {
	valid := []string{
		"A", "a", // 先 normalize 再校验；小写 a 在 normalize 后是 A
		"6ZJ46H", "ABC123", "123456",
		"电影", "电影房间", "一起看",
		"看A1", "a", "z9",
		"好电影", "123电影", "电影123",
	}
	for _, c := range valid {
		if err := validateRoomCode(normalizeRoomCode(c)); err != nil {
			t.Errorf("合法房间名 %q 被拒绝: %v", c, err)
		}
	}

	invalid := []string{
		"", "       ",
		"ABCDEFG", // 7 个
		"电影房间名字长", // 7 个汉字
		"ABCDEF1", // 7 个
		"A B",     // 空格
		"AB-1",    // 符号
		"AB_1",    // 下划线
		"AB!1",    // 符号
		"ｓｙｃ",     // 全角字母
		"东京😀",     // emoji
		"AB\tC",   // 中间制表符
		"AB\nC",   // 中间换行
		"你好，世界",   // 中文标点
		"ＡＢＣ",     // 全角
	}
	for _, c := range invalid {
		if err := validateRoomCode(normalizeRoomCode(c)); err == nil {
			t.Errorf("非法房间名 %q 被接受", c)
		}
	}
	// 超过 6 个 rune 时即便全是合法字符也必须拒绝。
	if err := validateRoomCode("一二三四五六七"); err == nil || err.Error() != invalidRoomCodeMsg {
		t.Errorf("超长房间名应返回固定文案，got %v", err)
	}
	if err := validateRoomCode("电影房间"); err != nil {
		t.Errorf("4 个汉字应合法，got %v", err)
	}
	if n := len([]rune("电影房间")); n != 4 {
		t.Fatalf("rune 计数前提错误: %d", n)
	}
}

// 首次 join 必须带 action；hello 成功之后，自动重连的 join 不能带 action。
func TestSyncClientJoinActionOnlyOnFirstJoin(t *testing.T) {
	sc := newSyncClient(nil, nil)
	if got := sc.joinMsg(); got.Action != "" {
		t.Fatalf("未 Connect 时 joinMsg 不应带 action，got %q", got.Action)
	}

	sc.mu.Lock()
	sc.server, sc.room, sc.name, sc.pass = "127.0.0.1:1", "电影A1", "阿豆", "pw"
	sc.joinAction = ActionCreate
	sc.mu.Unlock()

	first := sc.joinMsg()
	if first.Action != ActionCreate {
		t.Fatalf("首次 join 应携带 action=create，got %q", first.Action)
	}
	if first.Room != "电影A1" || first.Name != "阿豆" || first.Password != "pw" || first.Type != "join" {
		t.Fatalf("首次 join 字段不正确: %+v", first)
	}

	// hello 回来 = 真正进房成功；此后任何 join 都必须是自动重连，action 必须为空。
	sc.handle(Msg{Type: "hello", Room: "电影A1", State: "paused"})
	again := sc.joinMsg()
	if again.Action != "" {
		t.Fatalf("hello 之后的重连 join 不应带 action（否则 create 重连会报房间已存在），got %q", again.Action)
	}
	if again.Room != "电影A1" {
		t.Fatalf("重连必须使用服务器确认的房间码，got %q", again.Room)
	}

	// 序列化后的 wire 上也不能出现 action 字段。
	raw, _ := json.Marshal(again)
	if strings.Contains(string(raw), `"action"`) {
		t.Fatalf("重连 join 序列化后不应包含 action: %s", raw)
	}
	rawFirst, _ := json.Marshal(first)
	if !strings.Contains(string(rawFirst), `"action":"create"`) {
		t.Fatalf("首次 join 序列化应包含 action=create: %s", rawFirst)
	}

	// 重新 Connect 后 helloDone 复位：新一次进房又能带上 action。
	sc.mu.Lock()
	sc.helloDone = false
	sc.joinAction = ActionJoin
	sc.mu.Unlock()
	if got := sc.joinMsg(); got.Action != ActionJoin {
		t.Fatalf("重新进房应重新携带 action=join，got %q", got.Action)
	}
}

// joinAction 取值容错：只认 create / join，其余视为自动（空）。
func TestSyncClientJoinActionNormalization(t *testing.T) {
	sc := newSyncClient(nil, nil)
	sc.mu.Lock()
	sc.joinAction = normalizeJoinAction(" JOIN ")
	sc.mu.Unlock()
	if got := sc.joinMsg().Action; got != ActionJoin {
		t.Errorf("' JOIN ' 应规范为 join，got %q", got)
	}
	for _, bad := range []string{"", "auto", "delete", "createx"} {
		sc.mu.Lock()
		sc.joinAction = normalizeJoinAction(bad)
		sc.mu.Unlock()
		if got := sc.joinMsg().Action; got != "" {
			t.Errorf("非法 action %q 应被视为自动（空），got %q", bad, got)
		}
	}
}

// 首次进房被拒（joinError）：必须把服务端原文以 joinError 事件发给界面，
// 并且把客户端标成已关闭（不能让 readLoop 把它当普通断线去重连）。
func TestSyncClientJoinErrorPropagatesToUI(t *testing.T) {
	var events []SyncEvent
	sc := newSyncClient(func(ev SyncEvent) { events = append(events, ev) }, nil)
	sc.handle(Msg{Type: "joinError", Error: "房间已存在，请换一个房间名或改为加入房间"})

	if len(events) != 1 || events[0].Kind != "joinError" {
		t.Fatalf("应产生 1 个 joinError 事件，got %+v", events)
	}
	if msg, _ := events[0].Data.(string); msg != "房间已存在，请换一个房间名或改为加入房间" {
		t.Fatalf("joinError 载荷应为服务端原文，got %q", msg)
	}
	if !sc.isClosed() {
		t.Fatal("首次进房被拒后应标记 closed，避免被当成普通断线重连")
	}

	// 服务端返回空文案时给一个兜底提示，不能把空串抛给界面。
	events = nil
	sc2 := newSyncClient(func(ev SyncEvent) { events = append(events, ev) }, nil)
	sc2.handle(Msg{Type: "joinError", Error: "  "})
	if len(events) != 1 || events[0].Kind != "joinError" {
		t.Fatalf("空 joinError 也应产生事件，got %+v", events)
	}
	if msg, _ := events[0].Data.(string); msg == "" {
		t.Fatal("空 joinError 应有兜底文案")
	}
}

// 重连期间被拒（例如昵称被自己的旧连接占着）不能把界面打成"已断开"，
// 要留给下一轮重连重试；也不能被当成 joinError 事件。
func TestSyncClientJoinErrorDuringReconnectIsSilent(t *testing.T) {
	var events []SyncEvent
	sc := newSyncClient(func(ev SyncEvent) { events = append(events, ev) }, nil)
	sc.mu.Lock()
	sc.reconnecting = true
	sc.mu.Unlock()
	sc.handle(Msg{Type: "joinError", Error: "name already taken in room"})
	if len(events) != 0 {
		t.Fatalf("重连被拒不应产生事件，got %+v", events)
	}
	if sc.isClosed() {
		t.Fatal("重连被拒不应标记 closed（否则重连循环直接退出）")
	}
}

// 服务端 joinError → 界面提示的翻译。
func TestFriendlyJoinError(t *testing.T) {
	cases := []struct {
		server, action, want string
	}{
		{"房间已存在，请换一个房间名或改为加入房间", ActionCreate, "房间已存在，请换一个房间名或改为加入房间"},
		{"room already exists", ActionCreate, "房间已存在，请换一个房间名或改为加入房间"},
		{"房间不存在，请检查房间名是否正确", ActionJoin, "房间不存在，请检查房间名是否正确"},
		{"not found", ActionJoin, "房间不存在，请检查房间名是否正确"},
		{"房间名最多 6 个字符，仅支持中文、英文字母和数字", ActionCreate, "房间名最多 6 个字符，仅支持中文、英文字母和数字"},
		{"name already taken in room", ActionJoin, "该昵称已被房间里的成员占用，请换一个昵称"},
		{"wrong room password", ActionJoin, "房间密码不正确，请检查后重试"},
		{"room full (max 5)", ActionJoin, "房间人数已满"},
		{"name required", ActionJoin, "请填写昵称"},
		{"请输入房间名", ActionJoin, "请填写房间名"},
		{"unknown action: x (expected create/join)", ActionCreate, "服务器版本过旧，暂不支持该操作，请升级服务器"},
		{"", ActionJoin, "加入房间失败，请稍后重试"},
		{"some brand new error", ActionJoin, "some brand new error"}, // 未知错误原样保留
	}
	for _, c := range cases {
		if got := friendlyJoinError(c.server, c.action); got != c.want {
			t.Errorf("friendlyJoinError(%q, %q) = %q, want %q", c.server, c.action, got, c.want)
		}
	}
}

// 旧版服务器（无 action 语义）下，create 撞到已有房间会静默 created=false：应给出明确提示。
func TestEnsureRoomActionHint(t *testing.T) {
	if got := ensureRoomActionHint(ActionCreate, false); got == "" {
		t.Fatal("create 却进了已有房间（旧服务器静默加入）应有提示")
	}
	for _, c := range []struct {
		action  string
		created bool
	}{
		{ActionCreate, true},
		{ActionJoin, true},
		{ActionJoin, false},
		{"", false},
	} {
		if got := ensureRoomActionHint(c.action, c.created); got != "" {
			t.Errorf("ensureRoomActionHint(%q, %v) 不应有提示，got %q", c.action, c.created, got)
		}
	}
}

// CreateRoom 的自定义房间名校验必须发生在连接之前：非法/为空规则不能打到服务器。
func TestCreateRoomValidatesCustomRoomBeforeDial(t *testing.T) {
	a := NewApp()
	a.player = newPlayer(nil, nil) // 只需要非 nil 即可通过"已选视频"检查（不启动 mpv）
	a.cfg.Server = "127.0.0.1:1"
	defer a.stopSync()

	// 非法字符：本地先拒，不产生任何连接。
	if _, err := a.CreateRoom("坏名字!", "阿豆", ""); err == nil || !strings.Contains(err.Error(), "房间名") {
		t.Fatalf("非法自定义房间名应在本地被拒绝，got %v", err)
	}
	// 超过 6 个字：本地先拒。
	if _, err := a.CreateRoom("七个字的房间名", "阿豆", ""); err == nil {
		t.Fatalf("超长自定义房间名应被拒绝，got %v", err)
	}
	if a.sync != nil {
		t.Fatal("校验失败不应建立连接")
	}
}

// StartSync 的 action 传递与 CreateRoom/JoinRoom 的规范化结果（不真正拨号，只看送进 SyncClient 的状态）。
func TestRoomActionNormalization(t *testing.T) {
	if normalizeJoinAction("create") != ActionCreate || normalizeJoinAction("CREATE") != ActionCreate {
		t.Error("create 大小写应归一为 create")
	}
	if normalizeJoinAction("join") != ActionJoin || normalizeJoinAction(" Join ") != ActionJoin {
		t.Error("join 大小写/空白应归一为 join")
	}
	if normalizeJoinAction("") != "" || normalizeJoinAction("nope") != "" {
		t.Error("未知 action 应归一为空（自动语义）")
	}
}
