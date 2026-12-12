package main

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// 首次本地播放时没有 lastGoodPos 可回退。事件处理若在 readLoop 内同步查询
// time-pos/speed，查询响应就无法被同一循环读取，最终丢掉 play 上报。
func TestFirstLocalPlayQueriesMpvWithoutBlockingReadLoop(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	c := &MpvClient{
		conn:    clientConn,
		pending: map[int]chan json.RawMessage{},
		events:  make(chan mpvEvent, 64),
	}

	mpv = c
	ws = nil // 本测试只验证事件处理和 mpv 查询，不建立真实 WebSocket。
	helloRecv.Store(true)
	roomState.Store("paused")
	lastMemberState.Store("paused")

	readDone := make(chan struct{})
	eventDone := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		c.readLoop()
		close(readDone)
	}()
	go func() {
		c.eventLoop()
		close(eventDone)
	}()
	go func() {
		defer close(serverDone)
		if _, err := serverConn.Write([]byte("{\"event\":\"property-change\",\"id\":1,\"name\":\"pause\",\"data\":false}\n")); err != nil {
			return
		}
		scanner := bufio.NewScanner(serverConn)
		for scanner.Scan() {
			var req struct {
				Command   []string `json:"command"`
				RequestID int      `json:"request_id"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil || len(req.Command) != 2 || req.Command[0] != "get_property" {
				continue
			}
			var value float64
			switch req.Command[1] {
			case "time-pos":
				value = 12.5
			case "speed":
				value = 1.5
			default:
				continue
			}
			response, _ := json.Marshal(map[string]interface{}{
				"request_id": req.RequestID,
				"data":       value,
				"error":      "success",
			})
			if _, err := serverConn.Write(append(response, '\n')); err != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-readDone:
		case <-time.After(3 * time.Second):
			t.Error("readLoop did not stop")
		}
		close(c.events)
		select {
		case <-eventDone:
		case <-time.After(3 * time.Second):
			t.Error("eventLoop did not stop")
		}
		select {
		case <-serverDone:
		case <-time.After(3 * time.Second):
			t.Error("fake mpv server did not stop")
		}
		mpv = nil
		helloRecv.Store(false)
	})

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		state, _ := roomState.Load().(string)
		pos, posOK := lastGoodPos.Load().(float64)
		rate, rateOK := lastGoodRate.Load().(float64)
		if state == "playing" && posOK && pos == 12.5 && rateOK && rate == 1.5 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, _ := roomState.Load().(string)
	pos, posOK := lastGoodPos.Load().(float64)
	rate, rateOK := lastGoodRate.Load().(float64)
	t.Fatalf("first local play was not processed promptly: state=%q pos=%v/%v rate=%v/%v", state, pos, posOK, rate, rateOK)
}
