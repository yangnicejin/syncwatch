package main

import (
	"encoding/json"
	"testing"
	"time"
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
