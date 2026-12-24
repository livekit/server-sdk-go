package lksdk

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/server-sdk-go/v2/datatrack"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
)

// No advance of the virtual clock is needed. Even initial data publications
// pending connect setup must not stand in front of the next update.
func TestParticipantUpdatesDoNotWaitForConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan string, 10)
		release := make(chan struct{})
		r := &eventRoom{Room: NewRoom(&RoomCallback{
			OnParticipantConnected: func(p *RemoteParticipant) {
				if p.SID() == "PA" {
					<-release
				}
				events <- "connect " + p.SID()
			},
			OnParticipantDisconnected: func(p *RemoteParticipant) { events <- "disconnect " + p.SID() },
			ParticipantCallback: ParticipantCallback{
				OnMetadataChanged:    func(string, Participant) { events <- "metadata" },
				OnAttributesChanged:  func(map[string]string, Participant) { events <- "attributes" },
				OnTrackPublished:     func(*RemoteTrackPublication, *RemoteParticipant) { events <- "published" },
				OnDataTrackPublished: func(track *datatrack.RemoteTrack, _ *RemoteParticipant) { events <- string(track.Info().SID) },
			},
		})}
		defer r.engine.Close()
		dt := &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}
		r.update(active("PA", 1000, dt))
		synctest.Wait()
		old := r.GetParticipantBySID("PA")
		later := &livekit.DataTrackInfo{Sid: "DTR_2", PubHandle: 2, Name: "later"}
		next := withMedia(active("PA", 1000, dt, later), "m", audioTrack("TR", false))
		next.Attributes = map[string]string{"n": "1"}
		r.update(next)
		r.update(active("PB", 2000))
		r.OnParticipantDisconnect(old, livekit.DisconnectReason_UNKNOWN_REASON)
		r.update(gone("PA"))
		synctest.Wait()
		before := len(events)
		close(release)
		synctest.Wait()
		require.Equal(t, 4, before)
		close(events)
		var got []string
		for event := range events {
			got = append(got, event)
		}
		require.Equal(t, []string{"metadata", "attributes", "published", "DTR_2", "connect PA", "DTR_1", "disconnect PA", "connect PB"}, got)
		require.NotNil(t, r.GetParticipantBySID("PB"))
	})
}

// A replacement can reach the queue before the timer releases the initial
// publication. The disconnect must let that publication unblock connect.
func TestInitialDataTrackUnblocksConnectDuringRejoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		published := make(chan struct{})
		cancel := make(chan struct{})
		defer close(cancel)
		events := make(chan string, 3)
		r := &eventRoom{Room: NewRoom(&RoomCallback{
			OnParticipantConnected: func(p *RemoteParticipant) {
				if p.SID() == "PA" {
					select {
					case <-published:
					case <-cancel:
						return
					}
				}
				events <- "connect " + p.SID()
			},
			OnParticipantDisconnected: func(p *RemoteParticipant) { events <- "disconnect " + p.SID() },
			ParticipantCallback: ParticipantCallback{
				OnDataTrackPublished: func(*datatrack.RemoteTrack, *RemoteParticipant) { close(published) },
			},
		})}
		defer r.engine.Close()
		r.update(active("PA", 1000, &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}))
		synctest.Wait()
		r.update(active("PB", 2000))
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, events, 3)
		require.Equal(t, "connect PA", <-events)
		require.Equal(t, "disconnect PA", <-events)
		require.Equal(t, "connect PB", <-events)
	})
}

func TestMediaSubscriptionUnblocksConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		subscribed := make(chan struct{})
		connected := make(chan struct{})
		r := &eventRoom{Room: NewRoom(&RoomCallback{
			OnParticipantConnected: func(*RemoteParticipant) {
				select {
				case <-subscribed:
					close(connected)
				case <-time.After(500 * time.Millisecond):
				}
			},
			ParticipantCallback: ParticipantCallback{
				OnTrackSubscribed: func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) { close(subscribed) },
			},
		})}
		defer r.engine.Close()
		r.update(withMedia(active("PA", 1000), "", audioTrack("TR", false)))
		deliverMediaTrack(r.Room, "PA", "TR")
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		requireClosed(t, connected, "connect waiting for a media subscription")
	})
}

// A later metadata callback can be waiting for connect, which in turn is
// waiting for the initial publication. Releasing setup must break the cycle.
func TestInitialDataTrackUnblocksConnectDuringMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		published, connected := make(chan struct{}), make(chan struct{})
		release, cancel := make(chan struct{}), make(chan struct{})
		defer close(cancel)
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		events := make(chan string, 6)
		r := &eventRoom{Room: NewRoom(&RoomCallback{
			OnParticipantConnected: func(p *RemoteParticipant) {
				if p.SID() == "PA" {
					select {
					case <-published:
						close(connected)
					case <-cancel:
						return
					}
				}
				events <- "connect " + p.SID()
			},
			OnParticipantDisconnected: func(p *RemoteParticipant) { events <- "disconnect " + p.SID() },
			ParticipantCallback: ParticipantCallback{
				OnMetadataChanged: func(string, Participant) {
					events <- "metadata"
					select {
					case <-connected:
					case <-cancel:
					}
				},
				OnDataTrackPublished: func(*datatrack.RemoteTrack, *RemoteParticipant) {
					close(published)
					<-release
					events <- "published"
				},
				OnDataTrackUnpublished: func(*datatrack.RemoteTrack, *RemoteParticipant) { events <- "unpublished" },
			},
		})}
		defer r.engine.Close()
		dt := &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}
		r.update(active("PA", 1000, dt))
		synctest.Wait()
		r.update(withMedia(active("PA", 1000), "updated"))
		r.update(active("PB", 2000))
		synctest.Wait()
		require.Len(t, events, 1)
		require.Equal(t, "metadata", <-events)
		time.Sleep(trackSetupWait)
		synctest.Wait()
		require.Len(t, events, 1, "connect is still waiting for the initial track")
		require.Equal(t, "connect PA", <-events)
		unblock()
		synctest.Wait()
		require.Len(t, events, 4)
		require.Equal(t, "published", <-events)
		require.Equal(t, "unpublished", <-events)
		require.Equal(t, "disconnect PA", <-events)
		require.Equal(t, "connect PB", <-events)
	})
}
