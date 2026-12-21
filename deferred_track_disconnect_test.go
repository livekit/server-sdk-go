package lksdk

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

// Once a deferred track has passed the room's queue checks, disconnect can
// still win before the track is applied or while the participant handler runs.
// Only a handler that has already started may finish.
func TestDeferredSubscriptionStopsAtDisconnect(t *testing.T) {
	for _, pause := range []string{"beforeApply", "inParticipant"} {
		t.Run(pause, func(t *testing.T) {
			rec := &orderRec{start: time.Now()}
			paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			stopAt := func(point string) {
				if pause == point {
					close(paused)
					<-resume
				}
			}
			room := NewRoom(&RoomCallback{
				OnParticipantConnected: func(p *RemoteParticipant) {
					p.Callback.OnTrackSubscribed = func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
						rec.add("participant subscribed")
						stopAt("inParticipant")
					}
				},
				OnDisconnected: func() { rec.add("room disconnected") },
				ParticipantCallback: ParticipantCallback{
					OnTrackSubscribed: func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
						rec.add("room subscribed")
					},
				},
			})
			t.Cleanup(room.engine.Close)

			room.onMediaTrack("PA", "TR_B", func(p *RemoteParticipant) {
				defer close(done)
				stopAt("beforeApply")
				p.addSubscribedMediaTrack(&webrtc.TrackRemote{}, "TR_B", nil)
			})
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_B")})
			requireClosed(t, paused, "deferred subscription reaching "+pause)
			room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
			release()
			requireClosed(t, done, "deferred subscription")

			want := []string{"room disconnected"}
			if pause == "inParticipant" {
				want = []string{"participant subscribed", "room disconnected"}
			}
			require.Equal(t, want, rec.names())
		})
	}
}
