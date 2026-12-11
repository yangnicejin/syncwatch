//go:build windows

package main

import (
	"testing"
)

// 本文件守 T05 的持久化语义：滑杆只改语音音量，**不允许**顺手把 server/name/lastVideo 清掉。
// 前端的约定是 "GetConfig() 合并后 SaveConfig"，但合并逻辑只在前端等于把正确性押在
// JS 侧；这里从 Go 侧再钉一遍：局部对象（只带 voiceGainPct）也不能打掉其它字段。

func TestSaveConfigPartialKeepsOtherFields(t *testing.T) {
	t.Setenv("SYNCWATCH_AUTO_VIDEO", "1") // 调试模式：只改内存，不写用户目录
	a := NewApp()
	a.cfg = Config{Server: "example.com:8995", Name: "阿豆", LastVideo: `D:\a.mp4`}
	normalizeConfig(&a.cfg)

	// 模拟前端只提交语音音量
	g := 0
	if err := a.SaveConfig(Config{VoiceGainPct: &g}); err != nil {
		t.Fatalf("SaveConfig 失败: %v", err)
	}

	a.mu.Lock()
	got := a.cfg
	a.mu.Unlock()

	if got.Server != "example.com:8995" || got.Name != "阿豆" || got.LastVideo != `D:\a.mp4` {
		t.Fatalf("局部保存打掉了其它字段: %+v", got)
	}
	if got.voiceGainPct() != 0 {
		t.Errorf("0%% 必须能落盘（静音对方），got %d", got.voiceGainPct())
	}
}

func TestSaveConfigGainClampAndDucking(t *testing.T) {
	t.Setenv("SYNCWATCH_AUTO_VIDEO", "1")
	a := NewApp()
	a.cfg = Config{Server: "example.com:8995", Name: "阿豆"}
	normalizeConfig(&a.cfg)

	high := 500
	off := false
	if err := a.SaveConfig(Config{VoiceGainPct: &high, Ducking: &off}); err != nil {
		t.Fatalf("SaveConfig 失败: %v", err)
	}
	a.mu.Lock()
	got := a.cfg
	a.mu.Unlock()
	if got.voiceGainPct() != MaxVoiceGainPct {
		t.Errorf("500 应 clamp 到 %d，got %d", MaxVoiceGainPct, got.voiceGainPct())
	}
	if got.ducking() {
		t.Errorf("显式关闭 ducking 必须保持 false")
	}

	// 再提交一次"不含语音字段"的旧式保存（首页保存 server/name），语音设置不能被连带重置
	if err := a.SaveConfig(Config{Server: "other.example:8995", Name: "阿豆"}); err != nil {
		t.Fatalf("SaveConfig 失败: %v", err)
	}
	a.mu.Lock()
	got = a.cfg
	a.mu.Unlock()
	if got.voiceGainPct() != MaxVoiceGainPct || got.ducking() {
		t.Errorf("旧式保存不应重置语音设置: gain=%d ducking=%v", got.voiceGainPct(), got.ducking())
	}
	if got.Server != "other.example:8995" {
		t.Errorf("server 应更新，got %q", got.Server)
	}
}
