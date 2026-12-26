package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

func testMember(name string) *Member {
	return &Member{
		name: name,
		send: make(chan []byte, 8),
		done: make(chan struct{}),
	}
}

func TestSeekDebounceUsesFinalPositionAndOperator(t *testing.T) {
	a := testMember("A")
	b := testMember("B")
	r := &Room{
		code:    "TEST01",
		state:   "paused",
		rate:    1,
		anchor:  time.Now(),
		members: map[*Member]bool{a: true, b: true},
	}

	r.mu.Lock()
	r.applySeekLocked(a, 100)
	r.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	r.applySeekLocked(b, 200)
	r.mu.Unlock()

	select {
	case data := <-a.send:
		var msg Msg
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("sync JSON 解析失败: %v", err)
		}
		if msg.Type != "sync" || msg.Position != 200 || msg.Operator != "B" {
			t.Fatalf("最终 seek 广播不正确: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("等待最终 seek 广播超时")
	}

	select {
	case data := <-b.send:
		t.Fatalf("最后操作者不应收到自己的 seek 回显: %s", data)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestPlayCancelsPendingSeekBroadcast(t *testing.T) {
	a := testMember("A")
	b := testMember("B")
	r := &Room{
		code:    "TEST02",
		state:   "paused",
		rate:    1,
		anchor:  time.Now(),
		members: map[*Member]bool{a: true, b: true},
	}

	r.mu.Lock()
	r.applySeekLocked(a, 100)
	r.cancelSeekSyncLocked()
	r.mu.Unlock()

	select {
	case data := <-a.send:
		t.Fatalf("已取消的 seek 定时器仍然广播: %s", data)
	case data := <-b.send:
		t.Fatalf("已取消的 seek 定时器仍然广播: %s", data)
	case <-time.After(2 * SEEK_DEBOUNCE):
	}
}

// ---------- Issue #17：房间码规范化与校验 ----------

func TestNormalizeRoomCode(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"中文原样保留", "周末看片", "周末看片"},
		{"中文+小写英文+数字转大写", "一起看a1", "一起看A1"},
		{"全小写英文转大写", "room01", "ROOM01"},
		{"混合大小写转大写", "Room01", "ROOM01"},
		{"首尾空白被去掉", "  ab12  ", "AB12"},
		{"首尾全角空白被去掉", "\t\u3000一起看a1\u3000 ", "一起看A1"},
		{"已有大写保持不变", "已经A1", "已经A1"},
		{"空字符串", "", ""},
		{"纯空白", "   ", ""},
		{"数字不变", "123456", "123456"},
		{"非ASCII字母不转换", "ééé", "ééé"},
		{"符号原样保留", "a-b_1", "A-B_1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeRoomCode(tc.in); got != tc.want {
				t.Fatalf("normalizeRoomCode(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestValidateRoomCode(t *testing.T) {
	valid := []string{
		"周末看片",
		"一起看A1",  // 规范化后的 "一起看a1"
		"ROOM01", // 规范化后的 "Room01"
		"1",      // 1 字符下限
		"123456", // 6 字符上限
		"一二三四五六",
		"ABC123", // 已规范化的字母数字混合
		"A",
		"Z9",
	}
	for _, c := range valid {
		if err := validateRoomCode(c); err != nil {
			t.Fatalf("validateRoomCode(%q) 应通过，得到错误: %v", c, err)
		}
	}

	invalid := []string{
		"", "一二三四五六七", "1234567", "ABCDEFG",
		"abc123", // 小写字母必须先 normalize 再校验
		"周末 看片", "abc-1", "abc_1", "abc.1",
		"😀😀", "a😀b", "房间!@#",
		"a b",   // 中间空格
		"周末看片 ", // 未 normalize 的尾空格
		"ééé",   // 非 ASCII 字母
		"ＡＢＣ",   // 全角字母
		"a\tb",  // tab
	}
	for _, c := range invalid {
		err := validateRoomCode(c)
		if err == nil {
			t.Fatalf("validateRoomCode(%q) 应失败", c)
		}
		if err.Error() != invalidRoomCodeMsg {
			t.Fatalf("validateRoomCode(%q) 错误文案 = %q, want %q", c, err.Error(), invalidRoomCodeMsg)
		}
	}
}

// rune 计数边界：中文 6 字通过、7 字拒绝（按 rune 而不是 byte）。
func TestValidateRoomCodeRuneBoundary(t *testing.T) {
	six := "一二三四五六"
	if utf8.RuneCountInString(six) != 6 {
		t.Fatalf("测试数据 rune 计数错误: %d", utf8.RuneCountInString(six))
	}
	if err := validateRoomCode(six); err != nil {
		t.Fatalf("6 个汉字应通过: %v", err)
	}
	if err := validateRoomCode(six + "七"); err == nil {
		t.Fatal("7 个汉字应被拒绝")
	}
}

// ---------- Issue #17：handleJoin 端到端 WebSocket 测试 ----------

// resetRooms 清空全局 rooms，避免用例之间串味。
func resetRooms() {
	hubMu.Lock()
	rooms = map[string]*Room{}
	hubMu.Unlock()
}

// wsTestServer 起一个 httptest 服务器，暴露 /ws 与 serveWS。
func wsTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", serveWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
}

// dialAndJoin 连接 /ws 并发送一条 join，返回连接与随后读到的消息流通道。
// 读完第一条消息（hello 或 joinError）后由调用方决定后续读取。
func dialAndJoin(t *testing.T, srv *httptest.Server, join Msg) (*websocket.Conn, Msg) {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
	if err != nil {
		t.Fatalf("dial /ws 失败: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.WriteJSON(join); err != nil {
		t.Fatalf("写 join 失败: %v", err)
	}
	return c, readMsg(t, c, 3*time.Second)
}

// readMsg 在超时内读一条 JSON 消息；读失败返回空 Msg 并让测试失败。
func readMsg(t *testing.T, c *websocket.Conn, timeout time.Duration) Msg {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(timeout))
	var m Msg
	if err := c.ReadJSON(&m); err != nil {
		t.Fatalf("读消息失败: %v", err)
	}
	return m
}

// readUntil 读到指定 type 的消息（忽略广播过来的其它消息），超时失败。
func readUntil(t *testing.T, c *websocket.Conn, typ string, timeout time.Duration) Msg {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			t.Fatalf("等待 %q 消息超时", typ)
		}
		c.SetReadDeadline(time.Now().Add(rem))
		var m Msg
		if err := c.ReadJSON(&m); err != nil {
			t.Fatalf("等待 %q 时读消息失败: %v", typ, err)
		}
		if m.Type == typ {
			return m
		}
	}
}

func TestHandleJoinActionCreateEmptyRoomGeneratesRandomCode(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "", Name: "A"})
	if m.Type != "hello" {
		t.Fatalf("type=%q error=%q，期望 hello", m.Type, m.Error)
	}
	if !m.Created {
		t.Fatal("action=create 空房间应 created=true")
	}
	if utf8.RuneCountInString(m.Room) != 6 {
		t.Fatalf("随机房间码应为 6 位，得到 %q", m.Room)
	}
	if err := validateRoomCode(m.Room); err != nil {
		t.Fatalf("随机房间码应合法: %q err=%v", m.Room, err)
	}
}

func TestHandleJoinActionCreateCustomRoom(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "一起看a1", Name: "A"})
	if m.Type != "hello" {
		t.Fatalf("type=%q error=%q，期望 hello", m.Type, m.Error)
	}
	if m.Room != "一起看A1" {
		t.Fatalf("房间名应规范化为 一起看A1，得到 %q", m.Room)
	}
	if !m.Created {
		t.Fatal("新建自定义房间应 created=true")
	}
}

func TestHandleJoinActionCreateExistingRoomFails(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	// 先建一个房间。
	if m := func() Msg {
		_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "周末看片", Name: "A"})
		return m
	}(); m.Type != "hello" {
		t.Fatalf("建房失败: %+v", m)
	}
	// 同名再 create 必须被拒（不能静默加入）。
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "周末看片", Name: "B"})
	if m.Type != "joinError" {
		t.Fatalf("重复 create 应返回 joinError，得到 type=%q room=%q", m.Type, m.Room)
	}
	if !strings.Contains(m.Error, "房间已存在") {
		t.Fatalf("错误文案应包含 房间已存在，得到 %q", m.Error)
	}
}

func TestHandleJoinActionCreateInvalidRoomFails(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	for _, bad := range []string{"1234567", "abc-1", "周末 看片", "😀"} {
		_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: bad, Name: "A"})
		if m.Type != "joinError" {
			t.Fatalf("非法房间名 %q 应返回 joinError，得到 type=%q", bad, m.Type)
		}
		if m.Error != invalidRoomCodeMsg {
			t.Fatalf("非法房间名 %q 错误文案 = %q, want %q", bad, m.Error, invalidRoomCodeMsg)
		}
	}
}

func TestHandleJoinActionJoinExistingCaseInsensitive(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	if _, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "一起看A1", Name: "A"}); m.Type != "hello" {
		t.Fatalf("建房失败: %+v", m)
	}
	// 用小写、带空白再 join，应命中同一房间且 created=false。
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: " 一起看a1 ", Name: "B"})
	if m.Type != "hello" {
		t.Fatalf("join 已存在房间应成功，得到 type=%q error=%q", m.Type, m.Error)
	}
	if m.Room != "一起看A1" {
		t.Fatalf("join 返回房间应规范化，得到 %q", m.Room)
	}
	if m.Created {
		t.Fatal("加入已存在房间 created 应为 false")
	}
}

func TestHandleJoinActionJoinNonExistentRoomFails(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "不存在的房", Name: "A"})
	if m.Type != "joinError" {
		t.Fatalf("加入不存在房间应返回 joinError，得到 type=%q", m.Type)
	}
	if !strings.Contains(m.Error, "房间不存在") {
		t.Fatalf("错误文案应包含 房间不存在，得到 %q", m.Error)
	}
	// 且不得偷偷建出房间。
	hubMu.Lock()
	n := len(rooms)
	hubMu.Unlock()
	if n != 0 {
		t.Fatalf("join 失败不应创建房间，rooms 数量=%d", n)
	}
}

func TestHandleJoinActionEmptyJoinsEmptyRoomFails(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "", Name: "A"})
	if m.Type != "joinError" {
		t.Fatalf("action=join 空房间应返回 joinError，得到 type=%q", m.Type)
	}
	if !strings.Contains(m.Error, "请输入房间名") {
		t.Fatalf("错误文案应包含 请输入房间名，得到 %q", m.Error)
	}
}

func TestHandleJoinLegacyActionAutoCreatesRoom(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Room: "LEGACY", Name: "A"})
	if m.Type != "hello" {
		t.Fatalf("旧客户端 join 应自动建房，得到 type=%q error=%q", m.Type, m.Error)
	}
	if !m.Created {
		t.Fatal("旧客户端 join 不存在的房间应 created=true")
	}
	if m.Room != "LEGACY" {
		t.Fatalf("房间应为 LEGACY，得到 %q", m.Room)
	}
}

func TestHandleJoinLegacyActionNormalizesLowercase(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Room: "room01", Name: "A"})
	if m.Type != "hello" || m.Room != "ROOM01" {
		t.Fatalf("旧客户端小写房间名应规范化为 ROOM01，得到 %+v", m)
	}
	if !m.Created {
		t.Fatal("首次 join 应 created=true")
	}
	// 再次用不同大小写 join，应加入同一个房间。
	_, m = dialAndJoin(t, srv, Msg{Type: "join", Room: "Room01", Name: "B"})
	if m.Type != "hello" || m.Room != "ROOM01" {
		t.Fatalf("大小写不同应加入同一房间，得到 %+v", m)
	}
	if m.Created {
		t.Fatal("加入已有房间 created 应为 false")
	}
}

func TestHandleJoinUnknownActionFails(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	_, m := dialAndJoin(t, srv, Msg{Type: "join", Action: "explode", Room: "周末看片", Name: "A"})
	if m.Type != "joinError" {
		t.Fatalf("未知 action 应返回 joinError，得到 type=%q", m.Type)
	}
	if !strings.Contains(m.Error, "unknown action") {
		t.Fatalf("错误文案应包含 unknown action，得到 %q", m.Error)
	}
}

func TestHandleJoinCreateThenSecondMemberViaJoinGetsMembers(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "Room01", Name: "小明"})
	if ma.Type != "hello" || ma.Room != "ROOM01" {
		t.Fatalf("建房失败: %+v", ma)
	}
	_, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "room01", Name: "小红"})
	if mb.Type != "hello" || mb.Room != "ROOM01" || mb.Created {
		t.Fatalf("加入失败: %+v", mb)
	}
	if len(mb.Members) != 2 {
		t.Fatalf("hello.members 应有 2 人，得到 %d", len(mb.Members))
	}
	// 创建者应收到小红的 join 广播。
	_ = readUntil(t, a, "members", 2*time.Second)
}

// 验证自定义中文房间名的语音 token 房间名与 hello.room 一致（规范化后的 UTF-8）。
func TestVoiceTokenUsesNormalizedRoom(t *testing.T) {
	cfg := voiceConfig{url: "wss://voice.example.com", key: "devkey", secret: "devsecret"}
	tok, err := cfg.token("一起看A1", "小明")
	if err != nil {
		t.Fatalf("签发 token 失败: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT 结构错误: %q", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("base64 解码 token payload 失败: %v", err)
	}
	var payload voiceClaims
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("JSON 解析 token payload 失败: %v", err)
	}
	if payload.Video.Room != "一起看A1" {
		t.Fatalf("token 房间名 = %q, want %q", payload.Video.Room, "一起看A1")
	}
}

// ---------- Issue #18：Quick Hash / 片源一致性 / 房主 / 播放拦截 ----------

const (
	testHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// readWithin 在期限内读取下一条消息；超时返回 ok=false。
func readWithin(c *websocket.Conn, timeout time.Duration) (Msg, bool) {
	c.SetReadDeadline(time.Now().Add(timeout))
	var m Msg
	if err := c.ReadJSON(&m); err != nil {
		return Msg{}, false
	}
	return m, true
}

// expectNoMsg 断言在期限内没有收到指定 type 的消息。
func expectNoMsg(t *testing.T, c *websocket.Conn, typ string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return
		}
		m, ok := readWithin(c, rem)
		if !ok {
			return
		}
		if m.Type == typ {
			t.Fatalf("不应收到 %q 消息: %+v", typ, m)
		}
	}
}

// readCodeError 读取带指定 code 的 error 消息。
func readCodeError(t *testing.T, c *websocket.Conn, code string) Msg {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		m, ok := readWithin(c, time.Until(deadline))
		if !ok {
			t.Fatalf("等待 code=%s 的 error 超时", code)
		}
		if m.Type == "error" && m.Code == code {
			return m
		}
	}
}

// readMembers 读取 members 消息并返回 map[昵称]MemberInfo。
func readMembers(t *testing.T, c *websocket.Conn) (Msg, map[string]MemberInfo) {
	t.Helper()
	m := readUntil(t, c, "members", 3*time.Second)
	by := map[string]MemberInfo{}
	for _, mi := range m.Members {
		by[mi.Name] = mi
	}
	return m, by
}

// readMembersWhere 一直读到满足 pred 的 members 消息为止（中间其它 members 丢弃）。
// 每次 join/fileInfo 都会广播 members，测试需要跳过前一轮已经排队的广播。
func readMembersWhere(t *testing.T, c *websocket.Conn, desc string, pred func(Msg, map[string]MemberInfo) bool) (Msg, map[string]MemberInfo) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		m, ok := readWithin(c, time.Until(deadline))
		if !ok {
			t.Fatalf("等待 members(%s) 超时", desc)
		}
		if m.Type != "members" {
			continue
		}
		by := map[string]MemberInfo{}
		for _, mi := range m.Members {
			by[mi.Name] = mi
		}
		if pred(m, by) {
			return m, by
		}
	}
}

// readSync 读取指定 reason 的 sync 消息（空串表示任意）。
func readSync(t *testing.T, c *websocket.Conn, reason string) Msg {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		m, ok := readWithin(c, time.Until(deadline))
		if !ok {
			t.Fatalf("等待 sync(reason=%q) 超时", reason)
		}
		if m.Type == "sync" && (reason == "" || m.Reason == reason) {
			return m
		}
	}
}

func TestComputeQuickHash(t *testing.T) {
	// 小文件（<= 3×64KiB）：整文件 + uint64_be(size) 的 SHA-256。
	small := []byte("hello quick hash")
	h := sha256.New()
	h.Write(small)
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(len(small)))
	h.Write(sz[:])
	want := hex.EncodeToString(h.Sum(nil))
	if got := computeQuickHash(small); got != want || len(got) != 64 {
		t.Fatalf("小文件 QuickHash = %q, want %q（64 位小写十六进制）", got, want)
	}
	if strings.ToLower(want) != want {
		t.Fatal("QuickHash 应为小写十六进制")
	}

	// 边界：恰好 3×65536 走整文件分支；多 1 字节走 3 段采样分支。
	edge := make([]byte, 3*QuickHashChunkSize)
	if got := computeQuickHash(edge); len(got) != 64 {
		t.Fatalf("边界大小 QuickHash 长度错误: %d", len(got))
	}
	big := make([]byte, 3*QuickHashChunkSize+1)
	h2 := sha256.New()
	h2.Write(big[:QuickHashChunkSize])
	mid := (len(big) - QuickHashChunkSize) / 2
	h2.Write(big[mid : mid+QuickHashChunkSize])
	h2.Write(big[len(big)-QuickHashChunkSize:])
	binary.BigEndian.PutUint64(sz[:], uint64(len(big)))
	h2.Write(sz[:])
	wantBig := hex.EncodeToString(h2.Sum(nil))
	if got := computeQuickHash(big); got != wantBig {
		t.Fatalf("大文件 QuickHash = %q, want %q", got, wantBig)
	}

	// 中间字节不同 → 大文件哈希不同（采样覆盖 mid）。
	big2 := append([]byte(nil), big...)
	big2[mid+10] ^= 0xff
	if computeQuickHash(big2) == wantBig {
		t.Fatal("mid 段差异应导致 QuickHash 不同")
	}
	// 未采样区域（mid 之后、tail 之前的空隙）的差异不影响 QuickHash：
	// 用 5×64KiB 的文件，使其存在真正未被采样的区间。
	huge := make([]byte, 5*QuickHashChunkSize)
	hugeHash := computeQuickHash(huge)
	hugeMid := (len(huge) - QuickHashChunkSize) / 2
	if hugeMid+QuickHashChunkSize < len(huge)-QuickHashChunkSize {
		huge2 := append([]byte(nil), huge...)
		huge2[hugeMid+QuickHashChunkSize+10] ^= 0xff
		if computeQuickHash(huge2) != hugeHash {
			t.Fatal("未采样区域差异不应影响 QuickHash")
		}
	} else {
		t.Fatal("测试意图：5×64KiB 文件应存在未采样区间")
	}
}

func TestNormalizeFileHash(t *testing.T) {
	if got := normalizeFileHash("  " + strings.ToUpper(testHashA) + " "); got != testHashA {
		t.Fatalf("应去空白转小写，得到 %q", got)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if got := normalizeFileHash(bad); got != "" {
			t.Fatalf("非法哈希 %q 应返回空串，得到 %q", bad, got)
		}
	}
}

func TestComputeFileMatchLocked(t *testing.T) {
	match := func(mode string, r *Room, m *Member) string {
		r.verifyMode = mode
		return computeFileMatchLocked(r, m)
	}

	// 房间无参考 → pending。
	if got := match("strict", &Room{verifyMode: "strict"}, &Member{file: "a.mkv", fileHash: testHashA, duration: 100}); got != "pending" {
		t.Fatalf("无参考应 pending，得到 %q", got)
	}
	// 成员无片源信息 → pending。
	ref := &Room{refFile: "a.mkv", refDuration: 100, refHash: testHashA}
	if got := match("strict", ref, &Member{}); got != "pending" {
		t.Fatalf("成员无信息应 pending，得到 %q", got)
	}
	// strict：哈希一致 → ok（大小写不敏感）。
	if got := match("strict", ref, &Member{fileHash: strings.ToUpper(testHashA), duration: 100}); got != "ok" {
		t.Fatalf("strict 同哈希应 ok，得到 %q", got)
	}
	// strict：哈希不同（即使时长相同）→ mismatch。
	if got := match("strict", ref, &Member{fileHash: testHashB, duration: 100}); got != "mismatch" {
		t.Fatalf("strict 异哈希应 mismatch，得到 %q", got)
	}
	// strict：缺哈希 → mismatch。
	if got := match("strict", ref, &Member{duration: 100, file: "a.mkv"}); got != "mismatch" {
		t.Fatalf("strict 缺哈希应 mismatch，得到 %q", got)
	}
	// lenient：只比时长，±2s 内 → ok；超出 → mismatch；缺少时长 → pending。
	if got := match("lenient", ref, &Member{fileHash: testHashB, duration: 102}); got != "ok" {
		t.Fatalf("lenient 时长差 2s 应 ok，得到 %q", got)
	}
	if got := match("lenient", ref, &Member{fileHash: testHashB, duration: 102.1}); got != "mismatch" {
		t.Fatalf("lenient 时长差 2.1s 应 mismatch，得到 %q", got)
	}
	if got := match("lenient", ref, &Member{fileHash: testHashB}); got != "pending" {
		t.Fatalf("lenient 缺少时长应 pending，得到 %q", got)
	}
	// 旧房间（无 refHash）退回时长比对。
	legacy := &Room{refFile: "a.mkv", refDuration: 100}
	if got := match("strict", legacy, &Member{duration: 101}); got != "ok" {
		t.Fatalf("旧房间时长差 1s 应 ok，得到 %q", got)
	}
	if got := match("strict", legacy, &Member{duration: 103}); got != "mismatch" {
		t.Fatalf("旧房间时长差 3s 应 mismatch，得到 %q", got)
	}
}

// 建房者成为房主；房主离开后转给最早入房的在线成员；空房后下一位加入者成为房主。
func TestHostAssignmentAndTransfer(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "HOST01", Name: "A"})
	if ma.Type != "hello" || ma.Host != "A" || ma.VerifyMode != "strict" {
		t.Fatalf("建房者应为房主且默认 strict: %+v", ma)
	}
	if len(ma.Members) != 1 || !ma.Members[0].IsHost {
		t.Fatalf("hello.members 中 A 应 isHost=true: %+v", ma.Members)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "HOST01", Name: "B"})
	if mb.Type != "hello" || mb.Host != "A" {
		t.Fatalf("B 加入后房主仍应 A: %+v", mb)
	}
	// A 应收到 B 加入的 members 广播，host=A。
	_, byA := readMembersWhere(t, a, "A 为房主且 B 在线", func(m Msg, by map[string]MemberInfo) bool {
		return m.Host == "A" && len(by) == 2 && by["A"].IsHost && !by["B"].IsHost && by["B"].Online
	})
	if !byA["A"].IsHost || byA["B"].IsHost {
		t.Fatalf("members 广播中 A 应为房主: %+v", byA)
	}

	// A 离开 → 房主转给最早入房的 B（跳过队列里旧的 members 广播）。
	a.Close()
	_, by := readMembersWhere(t, b, "B 成为房主", func(m Msg, by map[string]MemberInfo) bool {
		return m.Host == "B" && by["B"].IsHost && len(by) == 1
	})
	if !by["B"].IsHost {
		t.Fatalf("A 离开后 B 应成为房主: %+v", by)
	}

	// B 也离开（房间变空）→ host 清空；C 重新加入成为房主。
	b.Close()
	deadline := time.Now().Add(2 * time.Second)
	var r *Room
	for {
		hubMu.Lock()
		r = rooms["HOST01"]
		hubMu.Unlock()
		r.mu.Lock()
		empty := len(r.members) == 0
		r.mu.Unlock()
		if empty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待房间变空超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.mu.Lock()
	hostAfterEmpty := r.host
	r.mu.Unlock()
	if hostAfterEmpty != "" {
		t.Fatalf("空房应清空 host，得到 %q", hostAfterEmpty)
	}
	// 重新加入：下一位加入者成为房主。
	_, mc := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "HOST01", Name: "C"})
	if mc.Type != "hello" || mc.Host != "C" {
		t.Fatalf("空房后下一位加入者应成为房主: %+v", mc)
	}
}

// 严格模式：哈希一致 → ok 且可 play；哈希不一致（即使时长相同）→ mismatch 且双方 play 都被拦截。
func TestStrictModePlayInterception(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "STRICT", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	mA, byA := readMembersWhere(t, a, "参考片源建立", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	if mA.RefHash != testHashA || mA.RefDuration != 120 || mA.RefFile != "movie.mkv" || mA.RefSize != 1000 {
		t.Fatalf("房间参考片源未按房主上报建立: %+v", mA)
	}
	if byA["A"].FileMatch != "ok" || byA["A"].FileHash != testHashA || byA["A"].Size != 1000 {
		t.Fatalf("A 的 fileMatch 应为 ok: %+v", byA["A"])
	}

	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "STRICT", Name: "B"})
	if mb.Type != "hello" || mb.RefHash != testHashA || mb.Host != "A" {
		t.Fatalf("hello 应携带参考片源与房主: %+v", mb)
	}
	// 严格模式下 B 未上报片源 → pending，play 被拦截。
	b.WriteJSON(Msg{Type: "play", Position: 10, Rate: 1})
	errMsg := readCodeError(t, b, CodeFileMismatch)
	if !strings.Contains(errMsg.Error, "严格校验") || !strings.Contains(errMsg.Error, "B") {
		t.Fatalf("错误文案应点名成员与模式: %q", errMsg.Error)
	}
	syncMsg := readSync(t, b, "fileMismatch")
	if syncMsg.State != "paused" {
		t.Fatalf("拦截后应下发 paused sync: %+v", syncMsg)
	}
	r := roomByCode(t, "STRICT")
	r.mu.Lock()
	st := r.state
	r.mu.Unlock()
	if st != "paused" {
		t.Fatalf("被拦截的 play 不应改变房间状态，得到 %q", st)
	}

	// B 上报哈希一致、时长相同 → ok，play 成功。
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "ok" && by["B"].FileHash == testHashA
	})
	readMembersWhere(t, a, "双人 ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})
	b.WriteJSON(Msg{Type: "play", Position: 10, Rate: 1})
	if s := readSync(t, a, ""); s.State != "playing" || s.Position != 10 {
		t.Fatalf("全员 ok 后 play 应生效: %+v", s)
	}
	// 房间已 playing 且双方都 ok：停回 paused 方便后续断言。
	b.WriteJSON(Msg{Type: "pause", Position: 10})
	readSync(t, a, "")

	// B 切换为哈希不同、时长相同 → mismatch；A 与 B 的 play 都应被拦截。
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashB})
	mB, byB := readMembersWhere(t, b, "B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "mismatch" && by["B"].FileHash == testHashB
	})
	if byB["B"].FileMatch != "mismatch" {
		t.Fatalf("同长度异哈希应 mismatch: %+v", byB["B"])
	}
	if mB.RefHash != testHashA {
		t.Fatalf("B 上报不应改写参考哈希: %+v", mB)
	}
	readMembersWhere(t, a, "A 看到 B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "mismatch"
	})

	// B（不匹配方）play 被拦截；房间暂时 paused，验证 play 被拦截且状态不变。
	r.mu.Lock()
	stBefore := r.state
	r.mu.Unlock()
	if stBefore != "paused" {
		t.Fatalf("准备条件：房间应 paused，得到 %q", stBefore)
	}
	b.WriteJSON(Msg{Type: "play", Position: 20})
	if errB := readCodeError(t, b, CodeFileMismatch); !strings.Contains(errB.Error, "B") {
		t.Fatalf("错误文案应点名 B: %q", errB.Error)
	}
	if s := readSync(t, b, "fileMismatch"); s.State != "paused" {
		t.Fatalf("B 应收到 paused sync: %+v", s)
	}
	// A（房主/匹配方）play 同样被拦截。
	a.WriteJSON(Msg{Type: "play", Position: 20})
	if errA := readCodeError(t, a, CodeFileMismatch); !strings.Contains(errA.Error, "B") {
		t.Fatalf("A 的错误文案应点名不匹配成员 B: %q", errA.Error)
	}
	if s := readSync(t, a, "fileMismatch"); s.State != "paused" {
		t.Fatalf("A 应收到 paused sync: %+v", s)
	}
	r.mu.Lock()
	st = r.state
	r.mu.Unlock()
	if st != "paused" {
		t.Fatalf("被拦截的 play 不应改变房间状态，得到 %q", st)
	}
	// A 不应收到其它成员的 sync（play 被拦截不会广播）。
	expectNoMsg(t, b, "sync", 150*time.Millisecond)
}

func roomByCode(t *testing.T, code string) *Room {
	t.Helper()
	hubMu.Lock()
	defer hubMu.Unlock()
	r, ok := rooms[code]
	if !ok {
		t.Fatalf("房间 %q 不存在", code)
	}
	return r
}

// 房间正在播放时，不一致成员上报 fileInfo → 房间自动暂停（reason=fileMismatch）。
func TestPlayingRoomAutoPausesOnMismatchedFileInfo(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "AUTO01", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "AUTO01", Name: "B"})
	if mb.Type != "hello" {
		t.Fatalf("加入失败: %+v", mb)
	}
	// 双方哈希一致后开始播放。
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, a, "参考片源建立", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	readMembersWhere(t, b, "看到 A 的参考片源", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "ok"
	})
	readMembersWhere(t, a, "A 看到 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})
	a.WriteJSON(Msg{Type: "play", Position: 30, Rate: 1})
	if s := readSync(t, b, ""); s.State != "playing" {
		t.Fatalf("全员 ok 应可播放: %+v", s)
	}

	// B 换成不一致片源 → 房间自动暂停并广播 sync(reason=fileMismatch)。
	b.WriteJSON(Msg{Type: "fileInfo", File: "other.mkv", Size: 2000, Duration: 120, FileHash: testHashB})
	// B 与 A 都应收到 autoPause 的 sync(reason=fileMismatch)。
	sA := readSync(t, a, "fileMismatch")
	if sA.State != "paused" || sA.Operator != "B" {
		t.Fatalf("A 应收到 paused sync(fileMismatch): %+v", sA)
	}
	sB := readSync(t, b, "fileMismatch")
	if sB.State != "paused" {
		t.Fatalf("B 应收到 paused sync(fileMismatch): %+v", sB)
	}
	r := roomByCode(t, "AUTO01")
	r.mu.Lock()
	st := r.state
	bm := (*Member)(nil)
	for mem := range r.members {
		if mem.name == "B" {
			bm = mem
		}
	}
	gotMatch, gotFile := "", ""
	if bm != nil {
		gotMatch = computeFileMatchLocked(r, bm)
		gotFile = bm.file
	}
	r.mu.Unlock()
	if st != "paused" {
		t.Fatalf("房间应已自动暂停，得到 %q", st)
	}
	if gotMatch != "mismatch" || gotFile != "other.mkv" {
		t.Fatalf("B 应为 mismatch 且文件已更新，得到 match=%q file=%q", gotMatch, gotFile)
	}
	// B 应收到 FILE_MISMATCH 错误。
	if errB := readCodeError(t, b, CodeFileMismatch); !strings.Contains(errB.Error, "B") {
		t.Fatalf("B 应收到点名错误: %q", errB.Error)
	}
}

// roomConfig：非房主被拒（HOST_ONLY）；房主切 lenient 后同长异哈希变 ok 且可 play；
// 播放中切回 strict 自动暂停。
func TestRoomConfigHostOnlyAndModeSwitch(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "CFG001", Name: "A"})
	if ma.Type != "hello" || ma.Host != "A" {
		t.Fatalf("建房失败: %+v", ma)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "CFG001", Name: "B"})
	if mb.Type != "hello" {
		t.Fatalf("加入失败: %+v", mb)
	}

	// 非房主修改校验模式 → HOST_ONLY。
	b.WriteJSON(Msg{Type: "roomConfig", VerifyMode: "lenient"})
	errMsg := readCodeError(t, b, CodeHostOnly)
	if errMsg.Error != "只有房主可以修改校验模式" {
		t.Fatalf("HOST_ONLY 文案不符: %q", errMsg.Error)
	}
	r := roomByCode(t, "CFG001")
	r.mu.Lock()
	mode := r.verifyMode
	r.mu.Unlock()
	if mode != "strict" {
		t.Fatalf("非房主不得修改模式，得到 %q", mode)
	}

	// 房主上报参考，B 上报同长异哈希 → strict 下 mismatch。
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, a, "参考建立", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	readMembersWhere(t, b, "看到参考", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashB})
	_, by := readMembersWhere(t, b, "B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "mismatch"
	})
	if by["B"].FileMatch != "mismatch" {
		t.Fatalf("strict 下 B 应为 mismatch: %+v", by["B"])
	}
	readMembersWhere(t, a, "A 看到 B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "mismatch"
	})
	r.mu.Lock()
	st0 := r.state
	r.mu.Unlock()
	if st0 != "paused" {
		t.Fatalf("准备条件：房间应 paused，得到 %q", st0)
	}

	// 房主切 lenient → B 翻转为 ok，可 play。
	a.WriteJSON(Msg{Type: "roomConfig", VerifyMode: "lenient"})
	mA, byA := readMembersWhere(t, a, "lenient 后 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return m.VerifyMode == "lenient"
	})
	if mA.VerifyMode != "lenient" || byA["B"].FileMatch != "ok" {
		t.Fatalf("切 lenient 后 B 应 ok: verifyMode=%q B=%+v", mA.VerifyMode, byA["B"])
	}
	readMembersWhere(t, b, "B 看到 lenient", func(m Msg, by2 map[string]MemberInfo) bool {
		return m.VerifyMode == "lenient" && by2["B"].FileMatch == "ok"
	})
	a.WriteJSON(Msg{Type: "play", Position: 50, Rate: 1})
	if s := readSync(t, b, ""); s.State != "playing" {
		t.Fatalf("lenient 下同长异哈希应可播放: %+v", s)
	}

	// 播放中房主切回 strict → B 变 mismatch → 自动暂停。
	a.WriteJSON(Msg{Type: "roomConfig", VerifyMode: "strict"})
	if s := readSync(t, a, "fileMismatch"); s.State != "paused" {
		t.Fatalf("切回 strict 应自动暂停: %+v", s)
	}
	if s := readSync(t, b, "fileMismatch"); s.State != "paused" {
		t.Fatalf("B 应收到 paused sync: %+v", s)
	}
	r.mu.Lock()
	st, mode := r.state, r.verifyMode
	r.mu.Unlock()
	if st != "paused" || mode != "strict" {
		t.Fatalf("切回 strict 后应 paused/strict，得到 state=%q mode=%q", st, mode)
	}
}

// ---------- Issue #16：房内换片（switchVideo / videoEpoch / refSwitcher） ----------

const (
	testHashC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	// ep02 换片后的 Quick Hash（与 A/B 最初的 movie.mkv 哈希不同）。
	testHashEp02 = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// recordRestStates 在房间锁内记录每个成员的状态与最近心跳位置，用于断言 switchVideo 的成员级重置。
func recordRestStates(t *testing.T, code string) map[string]struct {
	state string
	pos   float64
} {
	t.Helper()
	r := roomByCode(t, code)
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]struct {
		state string
		pos   float64
	}{}
	for mem := range r.members {
		out[mem.name] = struct {
			state string
			pos   float64
		}{mem.state, mem.lastPos}
	}
	return out
}

// 完整 Issue #16 端到端流程：
// 播放中（120s）房主 switchVideo → 房间重置 paused@0、videoEpoch 1→2，
// 其他成员收到 sync{reason:switchVideo}+members(pending)；play 被拦截；
// 其他成员先报错误哈希（mismatch，play 仍拦截），再报匹配哈希（ok），play 成功。
func TestSwitchVideoHostResetsRoomAndOthersVerifyNewVideo(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "SWTCH1", Name: "A"})
	if ma.Type != "hello" || ma.Host != "A" {
		t.Fatalf("建房失败: %+v", ma)
	}
	if ma.VideoEpoch != 1 {
		t.Fatalf("新房间 videoEpoch 应为 1，得到 %d", ma.VideoEpoch)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "SWTCH1", Name: "B"})
	if mb.Type != "hello" || mb.VideoEpoch != 1 {
		t.Fatalf("B 加入失败: %+v", mb)
	}
	// 双方上报同一片源 movie.mkv → 参考建立、全员 ok。
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	mA, byA := readMembersWhere(t, a, "参考建立", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA && by["A"].FileMatch == "ok"
	})
	if mA.RefSwitcher != "A" {
		t.Fatalf("首个建立参考的成员应为 refSwitcher=A: %+v", mA)
	}
	if byA["A"].FileMatch != "ok" || byA["A"].VideoEpoch != 1 {
		t.Fatalf("A 建立参考后应 ok 且 videoEpoch=1: %+v", byA["A"])
	}
	readMembersWhere(t, b, "B 看到参考", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefHash == testHashA
	})
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	_, byB := readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "ok"
	})
	if byB["B"].VideoEpoch != 1 {
		t.Fatalf("B 上报 fileInfo 后 videoEpoch 应=1，得到 %+v", byB["B"])
	}
	readMembersWhere(t, a, "A 看到 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})

	// 播放到 120s 附近。
	a.WriteJSON(Msg{Type: "play", Position: 120, Rate: 1})
	if s := readSync(t, b, ""); s.State != "playing" || s.Position != 120 {
		t.Fatalf("全员 ok 应可播放: %+v", s)
	}
	// B 上报一次心跳位置 120，供后面断言 switchVideo 会重置 lastPos。
	b.WriteJSON(Msg{Type: "heartbeat", Position: 120, Rate: 1})

	// A（房主）在播放中发起 switchVideo 切到 ep02.mkv。
	a.WriteJSON(Msg{Type: "switchVideo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})

	// B 收到 sync{state:paused, position:0, reason:switchVideo, file:ep02.mkv, videoEpoch:2, operator:A}。
	sB := readSync(t, b, "switchVideo")
	if sB.State != "paused" || sB.Position != 0 || sB.Reason != "switchVideo" ||
		sB.File != "ep02.mkv" || sB.VideoEpoch != 2 || sB.Operator != "A" {
		t.Fatalf("B 应收到 switchVideo 的 paused@0 sync: %+v", sB)
	}
	// B 收到 members：videoEpoch=2、refSwitcher=A、B 为 pending、A 为 ok。
	mBcast, byBcast := readMembersWhere(t, b, "switchVideo 后 B pending", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["B"].FileMatch == "pending"
	})
	if mBcast.RefSwitcher != "A" || mBcast.RefFile != "ep02.mkv" ||
		mBcast.RefDuration != 240 || mBcast.RefHash != testHashEp02 || mBcast.RefSize != 2000 {
		t.Fatalf("房间参考应更新为 ep02.mkv/refSwitcher=A: %+v", mBcast)
	}
	if byBcast["A"].FileMatch != "ok" || byBcast["A"].VideoEpoch != 2 {
		t.Fatalf("发起者 A 应立即对齐新世代: %+v", byBcast["A"])
	}
	if byBcast["B"].FileMatch != "pending" || byBcast["B"].VideoEpoch != 1 {
		t.Fatalf("B 应保持 pending、videoEpoch=1: %+v", byBcast["B"])
	}
	// A（发起者）也应收到 members 广播、但不收到自己的 switchVideo sync 回显。
	mAcast, byAcast := readMembersWhere(t, a, "A 看到 members(epoch=2)", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["B"].FileMatch == "pending"
	})
	if mAcast.RefFile != "ep02.mkv" || byAcast["A"].FileMatch != "ok" || byAcast["B"].FileMatch != "pending" {
		t.Fatalf("A 的 members 不正确: %+v", byAcast)
	}

	// 房间播放状态已重置为 paused@0。等一小会儿让心跳抵达后再断言成员状态/lastPos 已归零。
	time.Sleep(50 * time.Millisecond)
	rs := recordRestStates(t, "SWTCH1")
	if rs["B"].state != "paused" || rs["B"].pos != 0 {
		t.Fatalf("B 的播放状态/心跳位置应被重置为 paused/0: %+v", rs["B"])
	}
	r := roomByCode(t, "SWTCH1")
	r.mu.Lock()
	st, pos, epoch := r.state, r.position, r.videoEpoch
	r.mu.Unlock()
	if st != "paused" || pos != 0 || epoch != 2 {
		t.Fatalf("房间应重置为 paused@0, epoch=2，得到 state=%q pos=%v epoch=%d", st, pos, epoch)
	}

	// B 仍为 pending：A 与 B 的 play 都被拦截（FILE_MISMATCH + paused sync）。
	a.WriteJSON(Msg{Type: "play", Position: 5})
	errA := readCodeError(t, a, CodeFileMismatch)
	if !strings.Contains(errA.Error, "B") {
		t.Fatalf("拦截文案应点名 pending 的 B: %q", errA.Error)
	}
	readSync(t, a, "fileMismatch")
	b.WriteJSON(Msg{Type: "play", Position: 5})
	readCodeError(t, b, CodeFileMismatch)
	readSync(t, b, "fileMismatch")

	// B 上报错误哈希 → mismatch，play 仍被拦截。
	b.WriteJSON(Msg{Type: "fileInfo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashB})
	_, byBad := readMembersWhere(t, b, "B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "mismatch" && by["B"].FileHash == testHashB
	})
	if byBad["B"].VideoEpoch != 2 {
		t.Fatalf("B 报错哈希也应已对齐新世代 2: %+v", byBad["B"])
	}
	readMembersWhere(t, a, "A 看到 B mismatch", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "mismatch"
	})
	a.WriteJSON(Msg{Type: "play", Position: 5})
	readCodeError(t, a, CodeFileMismatch)
	readSync(t, a, "fileMismatch")

	// B 上报匹配哈希（ep02）→ ok，play 成功。
	b.WriteJSON(Msg{Type: "fileInfo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})
	_, byGood := readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool {
		return by["B"].FileMatch == "ok" && by["B"].FileHash == testHashEp02
	})
	if byGood["B"].VideoEpoch != 2 || byGood["A"].FileMatch != "ok" {
		t.Fatalf("B 上报匹配哈希后应 ok: %+v", byGood)
	}
	readMembersWhere(t, a, "A 看到 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})
	a.WriteJSON(Msg{Type: "play", Position: 0, Rate: 1})
	if s := readSync(t, b, ""); s.State != "playing" || s.Position != 0 {
		t.Fatalf("全员 ok 后应从 0 开始播放: %+v", s)
	}
	r.mu.Lock()
	st = r.state
	r.mu.Unlock()
	if st != "playing" {
		t.Fatalf("房间应为 playing，得到 %q", st)
	}
	// 发起者 A 不应收到自己的 switchVideo sync 回显（超时读取放在测试末尾，避免连接失效）。
	expectNoMsg(t, a, "sync", 150*time.Millisecond)
}

// 非房主在全员匹配时发起 switchVideo：同样有效，更新 refSwitcher/refFile，并通知房主重新选片。
func TestSwitchVideoNonHostInitiatesAndNotifiesHost(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "SWTCH2", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "SWTCH2", Name: "B"})
	if mb.Type != "hello" {
		t.Fatalf("加入失败: %+v", mb)
	}
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, a, "参考建立", func(m Msg, by map[string]MemberInfo) bool { return m.RefHash == testHashA })
	readMembersWhere(t, b, "看到参考", func(m Msg, by map[string]MemberInfo) bool { return m.RefHash == testHashA })
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool { return by["B"].FileMatch == "ok" })
	readMembersWhere(t, a, "A 看到 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})
	a.WriteJSON(Msg{Type: "play", Position: 60, Rate: 1})
	readSync(t, b, "")

	// 非房主 B 发起 switchVideo 切到 ep02.mkv。
	b.WriteJSON(Msg{Type: "switchVideo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})

	// 房主 A 应收到 sync(reason=switchVideo) 与 members：A 为 pending，B 为 ok，refSwitcher=B。
	sA := readSync(t, a, "switchVideo")
	if sA.State != "paused" || sA.Position != 0 || sA.File != "ep02.mkv" || sA.VideoEpoch != 2 || sA.Operator != "B" {
		t.Fatalf("A 应收到 B 的 switchVideo sync: %+v", sA)
	}
	mA, byA := readMembersWhere(t, a, "A pending", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["A"].FileMatch == "pending"
	})
	if mA.RefSwitcher != "B" || mA.RefFile != "ep02.mkv" || byA["B"].FileMatch != "ok" || byA["B"].VideoEpoch != 2 {
		t.Fatalf("非房主 switchVideo 应更新 refSwitcher=B 且 B 对齐: %+v", byA)
	}
	// B（发起者）也收到 members，但没有自己的 sync 回显。
	_, byBm := readMembersWhere(t, b, "B 看到 members", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["A"].FileMatch == "pending"
	})
	if byBm["B"].FileMatch != "ok" || byBm["A"].FileMatch != "pending" {
		t.Fatalf("B 的 members 应 B=ok/A=pending: %+v", byBm)
	}

	// 房主 A 需重新选片上报匹配哈希后才可 play。
	b.WriteJSON(Msg{Type: "play", Position: 0})
	readCodeError(t, b, CodeFileMismatch)
	readSync(t, b, "fileMismatch")
	a.WriteJSON(Msg{Type: "fileInfo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})
	readMembersWhere(t, a, "A ok", func(m Msg, by map[string]MemberInfo) bool { return by["A"].FileMatch == "ok" })
	readMembersWhere(t, b, "B 看到 A ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["A"].FileMatch == "ok"
	})
	b.WriteJSON(Msg{Type: "play", Position: 0})
	if s := readSync(t, a, ""); s.State != "playing" {
		t.Fatalf("A 重新选片校验后 play 应成功: %+v", s)
	}
	// 发起者 B 不应收到自己的 sync 回显（放在测试末尾）。
	expectNoMsg(t, b, "sync", 150*time.Millisecond)
}

// 发起者 switchVideo 时 duration=0，随后补报 fileInfo 带 duration>0 → refDuration 干净更新。
func TestSwitchVideoLateDurationUpdatesRef(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "SWTCH3", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	b, mb := dialAndJoin(t, srv, Msg{Type: "join", Action: "join", Room: "SWTCH3", Name: "B"})
	if mb.Type != "hello" {
		t.Fatalf("加入失败: %+v", mb)
	}
	// 旧片源 movie.mkv 时长 120。
	a.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, a, "参考建立", func(m Msg, by map[string]MemberInfo) bool { return m.RefHash == testHashA })
	readMembersWhere(t, b, "看到参考", func(m Msg, by map[string]MemberInfo) bool { return m.RefHash == testHashA })
	b.WriteJSON(Msg{Type: "fileInfo", File: "movie.mkv", Size: 1000, Duration: 120, FileHash: testHashA})
	readMembersWhere(t, b, "B ok", func(m Msg, by map[string]MemberInfo) bool { return by["B"].FileMatch == "ok" })
	readMembersWhere(t, a, "A 看到 B ok", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "ok"
	})

	// A 发起 switchVideo：duration=0（"时长尚未读出"），文件变化应清掉旧时长，refDuration 不应仍是 120。
	a.WriteJSON(Msg{Type: "switchVideo", File: "ep02.mkv", Size: 2000, Duration: 0, FileHash: ""})
	mA, _ := readMembersWhere(t, a, "switchVideo 无时长", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2
	})
	if mA.RefFile != "ep02.mkv" || mA.RefHash != "" {
		t.Fatalf("switchVideo 应更新 refFile 并清空旧哈希: %+v", mA)
	}
	if mA.RefDuration != 0 {
		t.Fatalf("换片后旧时长 120 不应残留，refDuration 应=0，得到 %v", mA.RefDuration)
	}
	readSync(t, b, "switchVideo")
	readMembersWhere(t, b, "B pending", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["B"].FileMatch == "pending"
	})

	// A 补报 fileInfo：同一文件补上 duration/hash → 应更新到房间参考（refSwitcher=A）。
	a.WriteJSON(Msg{Type: "fileInfo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})
	mA2, byA2 := readMembersWhere(t, a, "refDuration 更新", func(m Msg, by map[string]MemberInfo) bool {
		return m.RefDuration == 240 && m.RefHash == testHashEp02
	})
	if mA2.RefSize != 2000 || mA2.RefSwitcher != "A" || byA2["A"].FileMatch != "ok" {
		t.Fatalf("补报 duration/hash 应更新参考: %+v", mA2)
	}
	// B 仍为 pending（未对齐新世代）。
	_, byB2 := readMembersWhere(t, b, "B 仍 pending", func(m Msg, by map[string]MemberInfo) bool {
		return len(by) == 2 && by["B"].FileMatch == "pending" && m.RefDuration == 240
	})
	if byB2["B"].FileMatch != "pending" {
		t.Fatalf("B 未上报新片应仍 pending: %+v", byB2["B"])
	}
}

// 单人房内 switchVideo：发起者始终 ok，可立即在新世代从 0 播放。
func TestSwitchVideoSoloMemberStaysOkAndCanPlay(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "SWTCH4", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	a.WriteJSON(Msg{Type: "switchVideo", File: "ep02.mkv", Size: 2000, Duration: 240, FileHash: testHashEp02})
	m, by := readMembersWhere(t, a, "单人 switchVideo ok", func(m Msg, by map[string]MemberInfo) bool {
		return m.VideoEpoch == 2 && by["A"].FileMatch == "ok"
	})
	if m.RefFile != "ep02.mkv" || m.RefHash != testHashEp02 || m.RefSwitcher != "A" {
		t.Fatalf("单人 switchVideo 参考不正确: %+v", m)
	}
	if by["A"].VideoEpoch != 2 {
		t.Fatalf("发起者 videoEpoch 应=2: %+v", by["A"])
	}
	// 立即从 0 播放：单人房无线程同步回显，直接断言房间状态。
	a.WriteJSON(Msg{Type: "play", Position: 0, Rate: 1})
	r := roomByCode(t, "SWTCH4")
	deadline := time.Now().Add(2 * time.Second)
	var st string
	var pos float64
	for {
		r.mu.Lock()
		st, pos = r.state, r.position
		r.mu.Unlock()
		if st == "playing" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st != "playing" || pos != 0 {
		t.Fatalf("单人换片后应可立即从 0 播放，得到 state=%q pos=%v", st, pos)
	}
	// 无其他成员：发起者不应收到任何 sync 回显（放在测试末尾）。
	expectNoMsg(t, a, "sync", 150*time.Millisecond)
}

// switchVideo 缺有效片源信息 → 收到 error 且不改变 videoEpoch/房间状态。
func TestSwitchVideoInvalidIgnored(t *testing.T) {
	resetRooms()
	srv := wsTestServer(t)
	a, ma := dialAndJoin(t, srv, Msg{Type: "join", Action: "create", Room: "SWTCH5", Name: "A"})
	if ma.Type != "hello" {
		t.Fatalf("建房失败: %+v", ma)
	}
	a.WriteJSON(Msg{Type: "switchVideo", File: "  ", Duration: 0, FileHash: "not-a-hash"})
	e := readUntil(t, a, "error", 2*time.Second)
	if e.Type != "error" || e.Error == "" {
		t.Fatalf("无效 switchVideo 应返回 error: %+v", e)
	}
	r := roomByCode(t, "SWTCH5")
	r.mu.Lock()
	epoch, refFile, refHash := r.videoEpoch, r.refFile, r.refHash
	r.mu.Unlock()
	if epoch != 1 || refFile != "" || refHash != "" {
		t.Fatalf("无效 switchVideo 不应改变房间，得到 epoch=%d refFile=%q refHash=%q", epoch, refFile, refHash)
	}
}
