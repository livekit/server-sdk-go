package lksdk

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

// Recheck of sdk/10-v2. The same class as the original data-packet finding, with a participant's
// attribute (or metadata) updates instead. Without the gate these run inline on the signal
// goroutine (participant.go updateInfo), one after another, so the app sees them in order and
// the last one is the current value. Here a held OnParticipantConnected handler outlives the
// replay's patience; attribute updates held during the join, and live ones after it, must still
// reach OnAttributesChanged in order.
func TestRecheckGateKeepsAttributeOrderPastPatience(t *testing.T) {
	g := &callbackGate{patience: 20 * time.Millisecond}
	var mu sync.Mutex
	var got []int
	release := make(chan struct{})
	cb := NewRoomCallback()
	cb.OnParticipantConnected = func(*RemoteParticipant) { <-release }
	cb.OnAttributesChanged = func(changed map[string]string, _ Participant) {
		n, _ := strconv.Atoi(changed["n"])
		mu.Lock()
		got = append(got, n)
		mu.Unlock()
	}
	w := g.wrap(cb)
	rp := &RemoteParticipant{}
	w.OnParticipantConnected(rp) // during the join
	const n = 20
	for i := 0; i < n/2; i++ {
		w.OnAttributesChanged(map[string]string{"n": strconv.Itoa(i)}, rp)
	}
	g.open()
	time.Sleep(40 * time.Millisecond) // past patience
	for i := n / 2; i < n; i++ { // live, in order on the signal goroutine
		w.OnAttributesChanged(map[string]string{"n": strconv.Itoa(i)}, rp)
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("%d of %d updates delivered: %v", len(got), n, got)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("attribute updates delivered out of order (app's last-seen value is %d, current is %d): %v", got[n-1], n-1, got)
		}
	}
}

// Same, with OnMetadataChanged: the app is left holding a stale metadata value.
func TestRecheckGateKeepsMetadataOrderPastPatience(t *testing.T) {
	g := &callbackGate{patience: 20 * time.Millisecond}
	var mu sync.Mutex
	var got []string
	release := make(chan struct{})
	cb := NewRoomCallback()
	cb.OnParticipantConnected = func(*RemoteParticipant) { <-release }
	cb.OnMetadataChanged = func(old string, _ Participant) {
		mu.Lock()
		got = append(got, old)
		mu.Unlock()
	}
	w := g.wrap(cb)
	rp := &RemoteParticipant{}
	w.OnParticipantConnected(rp)
	const n = 20
	for i := 0; i < n/2; i++ {
		w.OnMetadataChanged(strconv.Itoa(i), rp)
	}
	g.open()
	time.Sleep(40 * time.Millisecond)
	for i := n / 2; i < n; i++ {
		w.OnMetadataChanged(strconv.Itoa(i), rp)
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	mu.Lock()
	defer mu.Unlock()
	for i, v := range got {
		if v != strconv.Itoa(i) {
			t.Fatalf("metadata changes delivered out of order: %v", got)
		}
	}
}
