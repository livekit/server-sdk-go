package lksdk

import (
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
)

// Recheck of sdk/07-v2: a connect handler that runs 1.5 s. Updates after the one-second release
// may run beside it, but the old participant's disconnect and the rejoined participant's connect
// must still come after it returns, and a DISCONNECTED during it must not be reported first.
func TestRecheckSlowConnectThenUpdateRejoinAndLeave(t *testing.T) {
	var mu sync.Mutex
	var events []string
	add := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			add("connect-start " + rp.SID())
			if rp.SID() == "PA" || rp.SID() == "PB" {
				time.Sleep(1500 * time.Millisecond)
			}
			add("connect-end " + rp.SID())
		},
		OnParticipantDisconnected: func(rp *RemoteParticipant) { add("disconnect " + rp.SID()) },
		ParticipantCallback: ParticipantCallback{
			OnMetadataChanged: func(old string, p Participant) { add("metadata " + p.SID() + " " + p.Metadata()) },
		},
	})
	t.Cleanup(room.engine.Close)
	pi := func(sid string, v uint32, md string, joined int64, st livekit.ParticipantInfo_State) []*livekit.ParticipantInfo {
		return []*livekit.ParticipantInfo{{Sid: sid, Identity: "dev", State: st, Version: v, Metadata: md, JoinedAtMs: joined}}
	}
	room.OnParticipantUpdate(pi("PA", 1, "", 1000, livekit.ParticipantInfo_ACTIVE))
	time.Sleep(1100 * time.Millisecond)
	room.OnParticipantUpdate(pi("PA", 2, "m1", 1000, livekit.ParticipantInfo_ACTIVE))
	room.OnParticipantUpdate(pi("PB", 1, "", 2000, livekit.ParticipantInfo_ACTIVE)) // rejoin
	room.OnParticipantUpdate(pi("PA", 3, "", 1000, livekit.ParticipantInfo_DISCONNECTED))
	time.Sleep(1200 * time.Millisecond) // PB's connect is past its release
	room.OnParticipantUpdate(pi("PB", 2, "", 2000, livekit.ParticipantInfo_DISCONNECTED))
	time.Sleep(2 * time.Second)

	mu.Lock()
	defer mu.Unlock()
	t.Log(events)
	idx := map[string]int{}
	for i, e := range events {
		if _, ok := idx[e]; ok {
			t.Errorf("duplicate %q", e)
		}
		idx[e] = i
	}
	before := func(a, b string) {
		ia, oka := idx[a]
		ib, okb := idx[b]
		if !oka || !okb || ia > ib {
			t.Errorf("want %q before %q in %v", a, b, events)
		}
	}
	before("metadata PA m1", "connect-end PA") // released after 1 s
	before("connect-end PA", "disconnect PA")
	before("disconnect PA", "connect-start PB")
	before("connect-end PB", "disconnect PB")
	if len(events) != 7 {
		t.Errorf("want 7 events, got %v", events)
	}
}
