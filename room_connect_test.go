package lksdk

import (
	"net"
	"runtime"
	"testing"
	"time"
)

// A failed connect returns no room, so nothing the room started may be left running.
func TestFailedConnectLeavesNoGoroutines(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "ws://" + l.Addr().String()
	_ = l.Close() // nothing listens there now, so every connect fails at the dial

	before := runtime.NumGoroutine()
	const n = 20
	for i := 0; i < n; i++ {
		if room, err := ConnectToRoomWithToken(url, "token", NewRoomCallback()); err == nil {
			room.Disconnect()
			t.Fatal("connect to a closed port succeeded")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if left := runtime.NumGoroutine() - before; left > 0 {
		t.Fatalf("%d goroutines left after %d failed connects", left, n)
	}
}
