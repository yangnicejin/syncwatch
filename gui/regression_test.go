//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestSyncEventsIncludeRate(t *testing.T) {
	var events []SyncEvent
	sc := newSyncClient(func(ev SyncEvent) {
		events = append(events, ev)
	}, nil)

	sc.handle(Msg{Type: "hello", Room: "ROOM01", State: "paused", Position: 12, Rate: 1.25})
	sc.handle(Msg{Type: "sync", State: "playing", Position: 20, AnchorMs: time.Now().UnixMilli(), Rate: 1.5, Operator: "Peer"})
	sc.handle(Msg{Type: "forceSeek", State: "playing", Position: 30, Operator: "server(drift)"})

	if len(events) != 3 {
		t.Fatalf("应产生 3 个事件，实际 %d", len(events))
	}
	for i, want := range []float64{1.25, 1.5, 1.5} {
		data, ok := events[i].Data.(map[string]interface{})
		if !ok {
			t.Fatalf("事件 %d 载荷类型不正确: %T", i, events[i].Data)
		}
		if got, ok := data["rate"].(float64); !ok || got != want {
			t.Errorf("事件 %s 应携带 rate=%.2f，实际 %#v", events[i].Kind, want, data["rate"])
		}
	}
}

func TestIncompleteFileInfoDoesNotOverwriteCacheOrMarkSent(t *testing.T) {
	sc := newSyncClient(nil, nil)
	a := NewApp()
	a.sync = sc

	// 没有 WebSocket 时，有效信息可缓存供重连使用，但必须报告发送失败。
	if sc.SetFileInfo("movie.mkv", 123, 90, "") {
		t.Fatal("无连接时 SetFileInfo 不应报告发送成功")
	}
	a.trySendFileInfo(sc, "movie.mkv", 123, 0, "")
	if a.fileSent {
		t.Fatal("duration=0 不应把 fileSent 标记为 true")
	}

	sc.mu.Lock()
	file, dur, size := sc.lastFile, sc.lastDur, sc.lastSize
	sc.mu.Unlock()
	if file != "movie.mkv" || dur != 90 || size != 123 {
		t.Fatalf("有效片源缓存不正确: file=%q dur=%v size=%d", file, dur, size)
	}

	if sc.SetFileInfo("movie.mkv", 0, 0, "") {
		t.Fatal("不完整片源信息不应发送")
	}
	sc.mu.Lock()
	file, dur, size = sc.lastFile, sc.lastDur, sc.lastSize
	sc.mu.Unlock()

	if file != "movie.mkv" || dur != 90 || size != 123 {
		t.Fatalf("不完整信息覆盖了有效缓存: file=%q dur=%v size=%d", file, dur, size)
	}
	if a.fileSent {
		t.Fatal("发送失败不应把 fileSent 标记为 true")
	}
}

func TestValidRemoteRate(t *testing.T) {
	for _, rate := range []float64{0.5, 1, 1.5, 7.99} {
		if !validRemoteRate(rate) {
			t.Errorf("合法倍速 %.2f 被拒绝", rate)
		}
	}
	for _, rate := range []float64{0, -1, 8, 100} {
		if validRemoteRate(rate) {
			t.Errorf("非法倍速 %.2f 被接受", rate)
		}
	}
}

// 属性回调需要查询播放器时，readLoop 仍须读取查询响应；否则首次状态事件
// 会自等待两秒，并在队列中留下可能与后续远端状态冲突的旧事件。
func TestPlayerEventCallbackCanQueryWithoutBlockingReadLoop(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	processed := make(chan struct{}, 1)
	p := newPlayer(nil, nil)
	p.conn = clientConn
	callbackPaused, callbackOK := false, false
	p.onEvent = func(name string, value interface{}) {
		if name != "pause" {
			return
		}
		callbackPaused, callbackOK = p.IsPaused()
		processed <- struct{}{}
	}

	readDone := make(chan struct{})
	eventDone := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		p.readLoop()
		close(readDone)
	}()
	go func() {
		p.eventLoop()
		close(eventDone)
	}()
	go func() {
		defer close(serverDone)
		if _, err := serverConn.Write([]byte("{\"event\":\"property-change\",\"name\":\"pause\",\"data\":true}\n")); err != nil {
			return
		}
		scanner := bufio.NewScanner(serverConn)
		for scanner.Scan() {
			var req struct {
				Command   []string `json:"command"`
				RequestID int      `json:"request_id"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil || len(req.Command) != 2 || req.Command[0] != "get_property" || req.Command[1] != "pause" {
				continue
			}
			response, _ := json.Marshal(map[string]interface{}{
				"request_id": req.RequestID,
				"data":       true,
				"error":      "success",
			})
			if _, err := serverConn.Write(append(response, '\n')); err != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		p.Close()
		_ = serverConn.Close()
		select {
		case <-readDone:
		case <-time.After(3 * time.Second):
			t.Error("Player.readLoop did not stop")
		}
		select {
		case <-eventDone:
		case <-time.After(3 * time.Second):
			t.Error("Player.eventLoop did not stop")
		}
		select {
		case <-serverDone:
		case <-time.After(3 * time.Second):
			t.Error("fake mpv server did not stop")
		}
	})

	select {
	case <-processed:
		if !callbackOK || !callbackPaused {
			t.Fatalf("回调未读到真实暂停状态: paused=%v ok=%v", callbackPaused, callbackOK)
		}
	case <-time.After(time.Second):
		t.Fatal("属性回调查询播放器时阻塞了 readLoop")
	}
}
