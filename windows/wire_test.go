package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// wsTestHub 起一个最小 WebSocket 回声/收集服务器：把客户端发来的每条 JSON 消息投进 msgs。
func wsTestHub(t *testing.T) (url string, msgs chan Msg, closeFn func()) {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	msgs = make(chan Msg, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var m Msg
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			select {
			case msgs <- m:
			default:
			}
		}
	}))
	closeFn = srv.Close
	return "ws" + strings.TrimPrefix(srv.URL, "http"), msgs, closeFn
}

func dialTestWS(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial ws 失败: %v", err)
	}
	wsMu.Lock()
	ws = c
	wsMu.Unlock()
	return c
}

// joinRoom 发出的 join 消息在建房时应携带 verifyMode。
func TestJoinRoomCarriesVerifyModeOnCreate(t *testing.T) {
	url, msgs, closeSrv := wsTestHub(t)
	defer closeSrv()
	c := dialTestWS(t, url)
	defer func() {
		wsMu.Lock()
		ws = nil
		wsMu.Unlock()
		_ = c.Close()
	}()

	myName = "房主"
	roomCode = "ROOM01"
	roomAction = ActionCreate
	*verifyModeFlag = "lenient"
	defer func() { *verifyModeFlag = "strict" }()
	joinRoom(c)

	select {
	case m := <-msgs:
		if m.Type != "join" || m.VerifyMode != "lenient" || m.Room != "ROOM01" || m.Action != "create" {
			t.Fatalf("join 消息不符: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 join 消息")
	}

	// 加入已有房间（join）不应携带 verifyMode（由房主决定）。
	roomAction = ActionJoin
	joinRoom(c)
	select {
	case m := <-msgs:
		if m.Type != "join" || m.VerifyMode != "" || m.Action != "join" {
			t.Fatalf("join 已有房间不应携带 verifyMode: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 join 消息")
	}
}

// sendFileInfo 连续两次内容一致时只上报一次（去重），内容变化后再次上报。
func TestSendFileInfoDedupesUnchanged(t *testing.T) {
	resetVerifyState()
	resetLocalFileHash()
	url, msgs, closeSrv := wsTestHub(t)
	defer closeSrv()
	c := dialTestWS(t, url)
	defer func() {
		wsMu.Lock()
		ws = nil
		wsMu.Unlock()
		_ = c.Close()
	}()

	filePath = "movie.mkv"
	setLocalFileHash(testHashA, 1234)

	// 模拟 mpv 返回 duration=120（fakeMpv 其它属性为 null）。
	_, closeMpv := fakeMpv(t)
	defer closeMpv()

	// 第一次：应收到 fileInfo（含 Size/FileHash）。
	sendFileInfo()
	var first Msg
	select {
	case first = <-msgs:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到第一次 fileInfo")
	}
	if first.Type != "fileInfo" || first.File != "movie.mkv" || first.Size != 1234 || first.FileHash != testHashA {
		t.Fatalf("fileInfo 内容不符: %+v", first)
	}

	// 第二次：内容未变 → 不应再上报。
	sendFileInfo()
	select {
	case m := <-msgs:
		t.Fatalf("内容未变不应重复上报 fileInfo: %+v", m)
	case <-time.After(1200 * time.Millisecond):
	}

	// 内容变化 → 再次上报。
	setLocalFileHash(testHashB, 4321)
	sendFileInfo()
	select {
	case m := <-msgs:
		if m.Type != "fileInfo" || m.FileHash != testHashB || m.Size != 4321 {
			t.Fatalf("变化后 fileInfo 内容不符: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("内容变化后未上报 fileInfo")
	}

	// 收尾：恢复全局状态，避免影响后续测试。
	filePath = ""
	resetLocalFileHash()
}
