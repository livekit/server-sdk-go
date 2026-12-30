package lksdk

import (
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
)

// Recheck of sdk/07-v2. Same scenario as the original finding, but the connect handler's bound is
// 500 ms, under the one-second release. The update arrives at 50 ms. On the base commit
// OnParticipantConnected runs on its own goroutine and OnAttributesChanged on the signal
// goroutine, so the handler sees the update at once.
func TestRecheckConnectHandlerShortWaitForNextUpdate(t *testing.T) {
	ready := make(chan struct{}, 1)
	result := make(chan bool, 1)
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			select {
			case <-ready:
				result <- true
			case <-time.After(500 * time.Millisecond):
				result <- false
			}
		},
		ParticipantCallback: ParticipantCallback{
			OnAttributesChanged: func(changed map[string]string, _ Participant) {
				if changed["state"] == "ready" {
					ready <- struct{}{}
				}
			},
		},
	})
	t.Cleanup(room.engine.Close)

	room.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: "PA_1", Identity: "agent", State: livekit.ParticipantInfo_ACTIVE, Version: 1}})
	time.Sleep(50 * time.Millisecond)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: "PA_1", Identity: "agent", State: livekit.ParticipantInfo_ACTIVE, Version: 2,
		Attributes: map[string]string{"state": "ready"}}})

	select {
	case ok := <-result:
		if !ok {
			t.Fatal("OnParticipantConnected (500 ms bound) never saw the participant's attribute update: it is queued behind the handler")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnParticipantConnected never returned")
	}
}
