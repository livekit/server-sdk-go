package lksdk

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

// Recheck of sdk/10-v2's data fix with a slow OnDataPacket (one held packet takes longer than the
// patience, the rest are fast), interleaved with a slow nil-key callback and live packets that
// arrive while held ones are still draining.
func TestRecheckGateDataOrderSlowAndFast(t *testing.T) {
	for run := 0; run < 20; run++ {
		g := &callbackGate{patience: 10 * time.Millisecond}
		var mu sync.Mutex
		var got []int
		cb := NewRoomCallback()
		cb.OnTrackSubscriptionFailed = func(string, *RemoteParticipant) { time.Sleep(50 * time.Millisecond) }
		cb.OnDataPacket = func(data DataPacket, _ DataReceiveParams) {
			n, _ := strconv.Atoi(string(data.(*UserDataPacket).Payload))
			if n == 3 {
				time.Sleep(30 * time.Millisecond)
			}
			mu.Lock()
			got = append(got, n)
			mu.Unlock()
		}
		w := g.wrap(cb)
		send := func(i int) { w.OnDataPacket(&UserDataPacket{Payload: []byte(strconv.Itoa(i))}, DataReceiveParams{}) }
		send(0)
		w.OnTrackSubscriptionFailed("TR", nil)
		for i := 1; i < 6; i++ {
			send(i)
		}
		g.open()
		for i := 6; i < 40; i++ {
			time.Sleep(time.Millisecond)
			send(i)
		}
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		for i, v := range got {
			if v != i {
				t.Fatalf("run %d: out of order: %v", run, got)
			}
		}
		if len(got) != 40 {
			t.Fatalf("run %d: %d of 40: %v", run, len(got), got)
		}
		mu.Unlock()
	}
}
