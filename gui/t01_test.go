//go:build windows

package main

import (
	"encoding/json"
	"testing"
)

// 本文件覆盖 v1.0 T01 的两个"不能靠手测保证"的点：
//   1) 旧 config.json（只有 server/name/lastVideo）读进来后缺省值正确、不崩；
//   2) hello 里的 voiceUrl/voiceToken 能被解析、透传到 joined 事件与 VoiceConfig()。
// 只测纯逻辑，不碰用户真实配置目录（不做 saveConfigFile 往返）。

func TestNormalizeConfigLegacyFile(t *testing.T) {
	// 旧版本的配置文件长这样：三个字段，没有任何语音字段
	legacy := []byte(`{"server":" example.com:8995 ","name":"阿豆","lastVideo":"D:\\a.mp4"}`)
	var c Config
	if err := json.Unmarshal(legacy, &c); err != nil {
		t.Fatalf("旧配置应当能解析: %v", err)
	}
	normalizeConfig(&c)

	if c.Server != "example.com:8995" {
		t.Errorf("server 应被归一化，got %q", c.Server)
	}
	if c.voiceGainPct() != DefaultVoiceGainPct {
		t.Errorf("旧配置缺 voiceGainPct，应为默认 %d，got %d", DefaultVoiceGainPct, c.voiceGainPct())
	}
	if !c.ducking() {
		t.Errorf("旧配置缺 ducking，应为默认 true")
	}
	if c.MicDeviceId == nil || *c.MicDeviceId != "" {
		t.Errorf("缺 micDeviceId 应补成空串（系统默认）")
	}
	if c.SpeakerDeviceId == nil || *c.SpeakerDeviceId != "" {
		t.Errorf("缺 speakerDeviceId 应补成空串（系统默认）")
	}
}

func TestConfigZeroValuesAreLegal(t *testing.T) {
	// 0% / false / "" 都是合法值，不能被"缺省值补全"覆盖掉
	zero := 0
	off := false
	empty := ""
	c := Config{VoiceGainPct: &zero, Ducking: &off, MicDeviceId: &empty, SpeakerDeviceId: &empty}
	normalizeConfig(&c)
	if c.voiceGainPct() != 0 {
		t.Errorf("用户显式设置的 0%% 不应被改成默认值，got %d", c.voiceGainPct())
	}
	if c.ducking() {
		t.Errorf("用户显式关闭 ducking 不应被恢复成 true")
	}
}

func TestNormalizeConfigClampsGain(t *testing.T) {
	high := 999
	c := Config{VoiceGainPct: &high}
	normalizeConfig(&c)
	if c.voiceGainPct() != MaxVoiceGainPct {
		t.Errorf("越界增益应 clamp 到 %d，got %d", MaxVoiceGainPct, c.voiceGainPct())
	}

	low := -5
	c2 := Config{VoiceGainPct: &low}
	normalizeConfig(&c2)
	if c2.voiceGainPct() != 0 {
		t.Errorf("负增益应 clamp 到 0，got %d", c2.voiceGainPct())
	}
}

func TestSyncClientPassthroughVoiceConfig(t *testing.T) {
	var got map[string]interface{}
	sc := newSyncClient(func(ev SyncEvent) {
		if ev.Kind == "joined" {
			got, _ = ev.Data.(map[string]interface{})
		}
	}, nil)

	sc.handle(Msg{Type: "hello", Room: "ROOM01", State: "paused", VoiceUrl: "ws://voice.example", VoiceToken: "tok-123456"})

	url, token := sc.VoiceConfig()
	if url != "ws://voice.example" || token != "tok-123456" {
		t.Fatalf("SyncClient 未保存 voice 字段: url=%q token=%q", url, token)
	}
	if got == nil {
		t.Fatalf("joined 事件未发出")
	}
	if got["voiceUrl"] != "ws://voice.example" || got["voiceToken"] != "tok-123456" {
		t.Errorf("joined 事件未带上 voice 字段: %v", got)
	}

	// 重连到一个"没有语音"的房间：字段要清空，不能让前端继续拿旧 token 连旧房间
	sc2 := newSyncClient(func(SyncEvent) {}, nil)
	sc2.handle(Msg{Type: "hello", Room: "ROOM02"})
	if u, tk := sc2.VoiceConfig(); u != "" || tk != "" {
		t.Errorf("无语音房间应清空凭据，got url=%q tokenLen=%d", u, len(tk))
	}
}

func TestAppVoiceAvailableFlag(t *testing.T) {
	a := NewApp()

	if v, ok := a.GetState()["voiceAvailable"].(bool); !ok || v {
		t.Errorf("无语音房间 voiceAvailable 必须为 false，got %v", a.GetState()["voiceAvailable"])
	}
	if cfg := a.VoiceConfig(); len(cfg) != 0 {
		t.Errorf("无语音时 VoiceConfig() 必须返回空 map，got %v", cfg)
	}

	a.mu.Lock()
	a.voiceURL, a.voiceToken = "ws://voice.example", "tok"
	a.mu.Unlock()

	if v, ok := a.GetState()["voiceAvailable"].(bool); !ok || !v {
		t.Errorf("有语音时 voiceAvailable 必须为 true")
	}
	cfg := a.VoiceConfig()
	if cfg["url"] != "ws://voice.example" || cfg["token"] != "tok" {
		t.Errorf("VoiceConfig() 内容不对: %v", cfg)
	}

	// 离房要清空
	a.stopSync()
	if len(a.VoiceConfig()) != 0 {
		t.Errorf("LeaveRoom/stopSync 之后应清空语音凭据")
	}
}
