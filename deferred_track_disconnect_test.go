package lksdk

import (
	"sync"
	"testing"
	"testing/synctest"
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

func TestUnsubscribeStopsAtDisconnect(t *testing.T) {
	for _, removal := range []string{"unpublish", "leave"} {
		for _, pause := range []string{"subscribed", "participant unsubscribe"} {
			t.Run(removal+"/"+pause, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkUnsubscribeAtDisconnect(t, removal, pause)
				})
			})
		}
	}
}

func checkUnsubscribeAtDisconnect(t *testing.T, removal, pause string) {
	release := make(chan struct{})
	events := make(chan string, 3)
	r := &eventRoom{Room: NewRoom(&RoomCallback{
		OnParticipantConnected: func(p *RemoteParticipant) {
			p.Callback.OnTrackUnsubscribed = func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
				events <- "participant unsubscribe"
				if pause == "participant unsubscribe" {
					<-release
				}
			}
		},
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
				events <- "subscribed"
				if pause == "subscribed" {
					<-release
				}
			},
			OnTrackUnsubscribed: func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
				events <- "room unsubscribe"
			},
		},
	})}
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR", false)))
	deliverMediaTrack(r.Room, "PA", "TR")
	synctest.Wait()
	if removal == "leave" {
		r.update(gone("PA"))
	} else {
		r.update(active("PA", 1000))
	}
	synctest.Wait()
	r.Disconnect()
	synctest.Wait()
	waiting := len(r.participantEvents)
	close(release)
	synctest.Wait()
	if pause == "subscribed" {
		require.Zero(t, waiting, "disconnect should cancel the wait for the subscribed callback")
	}
	close(events)
	var got []string
	for event := range events {
		got = append(got, event)
	}
	want := []string{"subscribed"}
	if pause == "participant unsubscribe" {
		want = append(want, pause)
	}
	require.Equal(t, want, got)
}
