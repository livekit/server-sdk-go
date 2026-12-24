package lksdk

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissedDisconnectDoesNotRetainReplacedSIDs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &eventRoom{Room: NewRoom(nil)}
		defer r.engine.Close()
		for i := range 100 {
			r.update(active(fmt.Sprintf("P%d", i), 0))
		}
		// No DISCONNECTED for any predecessor. Even a stale update from
		// several rejoins ago must not displace the current participant.
		r.update(active("P1", 0))
		require.Equal(t, "P99", r.GetParticipantByIdentity("dev-1").SID())
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		r.lock.RLock()
		defer r.lock.RUnlock()
		require.Empty(t, r.replacedSIDs)
	})
}

func TestSlowConnectAllowsPublicationButPrecedesReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		published := make(chan struct{})
		events := make(chan string, 3)
		room := NewRoom(&RoomCallback{
			OnParticipantConnected: func(rp *RemoteParticipant) {
				if rp.SID() == "PA" {
					select {
					case <-published:
					case <-release:
						return
					}
					<-release
				}
				events <- "connected " + rp.SID()
			},
			OnParticipantDisconnected: func(rp *RemoteParticipant) { events <- "disconnected " + rp.SID() },
			ParticipantCallback: ParticipantCallback{
				OnTrackPublished: func(*RemoteTrackPublication, *RemoteParticipant) { close(published) },
			},
		})
		defer room.engine.Close()
		r := &eventRoom{Room: room}
		r.update(active("PA", 1000))
		synctest.Wait()
		r.update(withMedia(active("PA", 1000), "", audioTrack("TR", false)))
		r.update(active("PB", 2000))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-published:
		default:
			t.Error("publication stuck behind connect")
		}
		assert.Empty(t, events)
		close(release)
		synctest.Wait()
		require.Len(t, events, 3)
		require.Equal(t, "connected PA", <-events)
		require.Equal(t, "disconnected PA", <-events)
		require.Equal(t, "connected PB", <-events)
	})
}

func TestDisconnectDropsPendingReplacementWhileConnectWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		events := make(chan string, 3)
		room := NewRoom(&RoomCallback{
			OnParticipantConnected: func(rp *RemoteParticipant) {
				events <- "connect " + rp.SID()
				<-release
			},
			OnParticipantDisconnected: func(rp *RemoteParticipant) { events <- "disconnect " + rp.SID() },
		})
		r := &eventRoom{Room: room}
		r.update(active("PA", 0), active("PB", 0))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		r.Disconnect()
		synctest.Wait()
		require.Len(t, events, 1)
		require.Equal(t, "connect PA", <-events)
		require.Empty(t, r.replacedSIDs)
		require.Empty(t, r.participantEvents)
	})
}
