package lksdk

import (
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
)

// An OnParticipantConnected handler that waits (bounded) for the same participant's next update,
// here an attribute an agent sets once it is ready, gets it: the update arrives while the handler
// waits. Before the per-identity queue, OnParticipantConnected ran on its own goroutine and
// OnAttributesChanged on the signal goroutine, so this worked.
func TestReviewConnectHandlerCanWaitForTheParticipantsNextUpdate(t *testing.T) {
	ready := make(chan struct{}, 1)
	result := make(chan bool, 1)
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			select {
			case <-ready:
				result <- true
			case <-time.After(3 * time.Second):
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
			t.Fatal("OnParticipantConnected never saw the participant's attribute update: it is queued behind the handler")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnParticipantConnected never returned")
	}
}
