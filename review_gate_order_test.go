package lksdk

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
)

// Reliable data packets that arrive during the join, while an earlier held callback (here an
// OnParticipantConnected handler that does slow work, e.g. an RPC) outlives the replay's
// patience, must still reach OnDataPacket in the order they arrived: the room delivers them one
// after another on one goroutine, and ungated (or before the gate) they arrive in order.
func TestReviewGateKeepsDataPacketOrderPastPatience(t *testing.T) {
	g := &callbackGate{patience: 20 * time.Millisecond}
	var mu sync.Mutex
	var got []int
	release := make(chan struct{})
	cb := NewRoomCallback()
	cb.OnParticipantConnected = func(*RemoteParticipant) { <-release }
	cb.OnDataPacket = func(data DataPacket, _ DataReceiveParams) {
		n, _ := strconv.Atoi(string(data.(*UserDataPacket).Payload))
		mu.Lock()
		got = append(got, n)
		mu.Unlock()
	}
	w := g.wrap(cb)
	rp := &RemoteParticipant{}
	// during the join
	w.OnParticipantConnected(rp)
	const n = 20
	for i := 0; i < n/2; i++ {
		w.OnDataPacket(&UserDataPacket{Payload: []byte(strconv.Itoa(i))}, DataReceiveParams{})
	}
	g.open()
	time.Sleep(40 * time.Millisecond) // past patience
	// live packets after the join, still in order on the data goroutine
	for i := n / 2; i < n; i++ {
		w.OnDataPacket(&UserDataPacket{Payload: []byte(strconv.Itoa(i))}, DataReceiveParams{})
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("%d of %d packets delivered: %v", len(got), n, got)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("data packets delivered out of order: %v", got)
		}
	}
	_ = livekit.DataPacket_RELIABLE
}
