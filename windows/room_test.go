package main

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

// ---------- Issue #17：房间名规范化与校验 ----------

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
		"一起看A1", // 规范化后的 "一起看a1"
		"ROOM01", // 规范化后的 "Room01"
		"1",      // 1 字符下限
		"123456", // 6 字符上限
		"一二三四五六",
		"ABC123", // 已规范化的字母数字混合
		"A",
		"Z9",
		"中A1",
		"房主01",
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
		"a b",    // 中间空格
		"周末看片 ", // 未 normalize 的尾空格
		"ééé",    // 非 ASCII 字母
		"ＡＢＣ",    // 全角字母
		"a\tb",   // tab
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

// 6 个中文字符按 rune 计数应通过，第 7 个字应拒绝（按 rune 而不是 byte）。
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

// ---------- Issue #17：创建/加入意图解析与房间名解析 ----------

func TestParseRoomAction(t *testing.T) {
	cases := []struct {
		in    string
		want  RoomAction
		force bool
	}{
		{"", ActionAuto, false},
		{"  ", ActionAuto, false},
		{"create", ActionCreate, true},
		{"CREATE", ActionCreate, true},
		{" join ", ActionJoin, true},
		{"Join", ActionJoin, true},
	}
	for _, tc := range cases {
		got, force, err := parseRoomAction(tc.in)
		if err != nil || got != tc.want || force != tc.force {
			t.Fatalf("parseRoomAction(%q) = (%q, %v, %v), want (%q, %v, nil)", tc.in, got, force, err, tc.want, tc.force)
		}
	}
	if _, _, err := parseRoomAction("explode"); err == nil {
		t.Fatal("未知 -action 应返回错误")
	}
}

func TestDefaultActionForRoom(t *testing.T) {
	if got := defaultActionForRoom(""); got != ActionCreate {
		t.Fatalf("未指定 -room 时默认动作 = %q, want create", got)
	}
	if got := defaultActionForRoom("room01"); got != ActionJoin {
		t.Fatalf("指定 -room 时默认动作 = %q, want join", got)
	}
	if got := defaultActionForRoom("   "); got != ActionCreate {
		t.Fatalf("空白 -room 时默认动作 = %q, want create", got)
	}
}

func TestParseModeChoice(t *testing.T) {
	cases := []struct {
		in   string
		def  RoomAction
		want RoomAction
	}{
		{"", ActionCreate, ActionCreate},
		{"", ActionJoin, ActionJoin},
		{"1", ActionJoin, ActionCreate},
		{"2", ActionCreate, ActionJoin},
		{" create ", ActionJoin, ActionCreate},
		{"JOIN", ActionCreate, ActionJoin},
	}
	for _, tc := range cases {
		got, err := parseModeChoice(tc.in, tc.def)
		if err != nil || got != tc.want {
			t.Fatalf("parseModeChoice(%q, %q) = (%q, %v), want (%q, nil)", tc.in, tc.def, got, err, tc.want)
		}
	}
	if _, err := parseModeChoice("3", ActionCreate); err == nil {
		t.Fatal("非法模式输入应返回错误")
	}
}

func TestResolveCreateRoom(t *testing.T) {
	// 留空 = 服务器随机生成
	if code, err := resolveCreateRoom(""); err != nil || code != "" {
		t.Fatalf("resolveCreateRoom(%q) = (%q, %v), want (\"\", nil)", "", code, err)
	}
	if code, err := resolveCreateRoom("   "); err != nil || code != "" {
		t.Fatalf("resolveCreateRoom(空白) = (%q, %v), want (\"\", nil)", code, err)
	}
	// 合法自定义名：规范化后返回
	cases := []struct {
		in   string
		want string
	}{
		{"一起看a1", "一起看A1"},
		{" 周末看片 ", "周末看片"},
		{"room01", "ROOM01"},
		{"123456", "123456"},
	}
	for _, tc := range cases {
		code, err := resolveCreateRoom(tc.in)
		if err != nil || code != tc.want {
			t.Fatalf("resolveCreateRoom(%q) = (%q, %v), want (%q, nil)", tc.in, code, err, tc.want)
		}
	}
	// 非法自定义名必须报错，不能静默变成随机建房
	for _, bad := range []string{"一二三四五六七", "abc-1", "房间!@#", "😀"} {
		if code, err := resolveCreateRoom(bad); err == nil {
			t.Fatalf("resolveCreateRoom(%q) 应报错，得到 (%q, nil)", bad, code)
		}
	}
}

func TestResolveJoinRoom(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{" 一起看a1 ", "一起看A1"},
		{"ROOM01", "ROOM01"},
		{"周末看片", "周末看片"},
		{"123456", "123456"},
	}
	for _, tc := range cases {
		code, err := resolveJoinRoom(tc.in)
		if err != nil || code != tc.want {
			t.Fatalf("resolveJoinRoom(%q) = (%q, %v), want (%q, nil)", tc.in, code, err, tc.want)
		}
	}
	// 加入时房间名必填
	if _, err := resolveJoinRoom(""); err == nil || err.Error() != "请输入房间名" {
		t.Fatalf("resolveJoinRoom(空) 应返回「请输入房间名」，得到 %v", err)
	}
	if _, err := resolveJoinRoom("   "); err == nil {
		t.Fatal("resolveJoinRoom(空白) 应报错")
	}
	for _, bad := range []string{"一二三四五六七", "abc-1", "房间!@#", "😀"} {
		if code, err := resolveJoinRoom(bad); err == nil {
			t.Fatalf("resolveJoinRoom(%q) 应报错，得到 (%q, nil)", bad, code)
		}
	}
}

// Msg 的 action 字段必须按协议序列化为 "action" 且空值省略（旧客户端/重连兼容）。
func TestMsgActionJSON(t *testing.T) {
	for _, tc := range []struct {
		action RoomAction
		want   string
	}{
		{ActionCreate, `{"type":"join","room":"一起看A1","action":"create","name":"小明"}`},
		{ActionJoin, `{"type":"join","room":"一起看A1","action":"join","name":"小明"}`},
		{ActionAuto, `{"type":"join","room":"一起看A1","name":"小明"}`},
	} {
		data, _ := json.Marshal(Msg{Type: "join", Room: "一起看A1", Action: string(tc.action), Name: "小明"})
		if string(data) != tc.want {
			t.Fatalf("action=%q JSON = %s, want %s", tc.action, data, tc.want)
		}
	}
}
