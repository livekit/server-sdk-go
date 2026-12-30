package lksdk

import (
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"

	"github.com/livekit/server-sdk-go/v2/datatrack"
)

// Block the signal FIFO itself. Both the backlog and live updates must
// wait, even when the kind, participant and publication all change.
func TestCallbackGatePreservesSignalOrderAcrossRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{}
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		events := make(chan string, 32)
		cb := NewRoomCallback()
		cb.OnMetadataChanged = func(string, Participant) { <-release; events <- "metadata" }
		cb.OnAttributesChanged = func(map[string]string, Participant) { events <- "attributes" }
		cb.OnConnectionQualityChanged = func(u *livekit.ConnectionQualityInfo, _ Participant) { events <- "quality " + u.ParticipantSid }
		cb.OnIsSpeakingChanged = func(Participant) { events <- "speaking" }
		cb.OnTrackPublished = func(pub *RemoteTrackPublication, _ *RemoteParticipant) { events <- "publish " + pub.SID() }
		readerB := make(chan struct{}, 1)
		cb.OnTrackSubscribed = func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
			if pub.SID() == "TR_B" {
				readerB <- struct{}{}
				return
			}
			events <- "subscribe " + pub.SID()
		}
		cb.OnTrackSubscriptionPermissionChanged = func(*RemoteTrackPublication, bool, *RemoteParticipant) { events <- "permission" }
		cb.OnDataTrackPublished = func(*datatrack.RemoteTrack, *RemoteParticipant) { events <- "data track" }
		cb.OnDisconnected = func() { events <- "disconnect" }
		cb.OnDisconnectedWithReason = func(DisconnectionReason) { events <- "reason" }
		r := g.newRoom(cb)
		defer r.engine.Close()
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid: "PC", Identity: "c", Tracks: []*livekit.TrackInfo{{Sid: "TR_C"}},
		}})
		r.deferParticipantUpdate("PA", "TR_A", func(p *RemoteParticipant, subscribed trackSubscribedHandler) {
			p.addSubscribedMediaTrack(&webrtc.TrackRemote{}, "TR_A", nil, subscribed)
		})
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid: "PA", Identity: "a", Metadata: "new", Attributes: map[string]string{"a": "b"},
			Tracks:     []*livekit.TrackInfo{{Sid: "TR_A"}},
			DataTracks: []*livekit.DataTrackInfo{{Sid: "DTR_A", PubHandle: 1, Name: "data"}},
		}})
		openGateWithoutWaiting(t, g)
		r.OnConnectionQuality([]*livekit.ConnectionQualityInfo{{ParticipantSid: "PA"}})
		time.Sleep(2 * replayPatience)
		synctest.Wait()
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid: "PB", Identity: "b", Tracks: []*livekit.TrackInfo{{Sid: "TR_B"}},
		}})
		r.OnSpeakersChanged([]*livekit.SpeakerInfo{{Sid: "PB", Active: true}})
		r.OnSubscriptionPermissionUpdate(&livekit.SubscriptionPermissionUpdate{ParticipantSid: "PA", TrackSid: "TR_A"})
		r.OnConnectionQuality([]*livekit.ConnectionQualityInfo{{ParticipantSid: "PB"}, {ParticipantSid: "PA"}})
		// B's publication is queued behind metadata. C's already ran.
		r.GetParticipantBySID("PC").addSubscribedMediaTrack(&webrtc.TrackRemote{}, "TR_C", nil, nil)
		r.GetParticipantBySID("PB").addSubscribedMediaTrack(&webrtc.TrackRemote{}, "TR_B", nil, nil)
		r.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
		synctest.Wait()
		// Terminal notifications must reach a handler waiting for shutdown.
		require.Empty(t, readerB, "reader overtook its queued publication")
		require.Len(t, events, 4)
		require.Equal(t, "publish TR_C", <-events)
		require.Equal(t, "subscribe TR_C", <-events)
		require.Equal(t, "disconnect", <-events)
		require.Equal(t, "reason", <-events)
		finish()
		synctest.Wait()
		require.Len(t, readerB, 1, "reader still waiting after publication")
		close(events)
		var got []string
		for event := range events {
			got = append(got, event)
		}
		require.Equal(t, []string{
			"metadata", "attributes", "publish TR_A", "subscribe TR_A", "data track",
			"quality PA", "publish TR_B", "speaking", "permission", "quality PB", "quality PA",
		}, got)
		require.Empty(t, g.running)
	})
}

// Keep the inventory exhaustive, including fields promoted from ParticipantCallback.
// Future callbacks default to signal order but must be classified here.
func TestCallbackGateClassifiesAllRoomCallbacks(t *testing.T) {
	rp := &RemoteParticipant{}
	want := map[string]any{
		"OnParticipantConnected": rp, "OnParticipantDisconnected": rp,
		"OnReconnecting": reconnectKey{}, "OnSignalReconnecting": reconnectKey{}, "OnReconnected": reconnectKey{},
		"OnDataReceived": dataChannelKey{}, "OnDataPacket": dataChannelKey{}, "OnTranscriptionReceived": dataChannelKey{},
		"OnDisconnected": disconnectKey{}, "OnDisconnectedWithReason": disconnectKey{},
		"OnMetadataChanged": signalKey{}, "OnAttributesChanged": signalKey{},
		"OnConnectionQualityChanged": signalKey{}, "OnIsSpeakingChanged": signalKey{},
		"OnTrackPublished": signalKey{}, "OnTrackUnpublished": signalKey{}, "OnTrackUnsubscribed": signalKey{},
		"OnTrackMuted": signalKey{}, "OnTrackUnmuted": signalKey{}, "OnTrackSubscriptionPermissionChanged": signalKey{},
		"OnLocalTrackPublished": signalKey{}, "OnLocalTrackUnpublished": signalKey{}, "OnLocalTrackSubscribed": signalKey{},
		"OnDataTrackPublished": signalKey{}, "OnDataTrackUnpublished": signalKey{},
		"OnActiveSpeakersChanged": nil, "OnRoomMetadataChanged": nil, "OnRecordingStatusChanged": nil,
		"OnRoomMoved": nil, "OnRoomMovedWithSID": nil, "OnTrackSubscribed": nil, "OnTrackSubscriptionFailed": nil,
	}
	engine := &RTCEngine{}
	local, remote := &LocalTrackPublication{}, &RemoteTrackPublication{}
	local.engine, remote.engine = engine, engine
	for _, f := range reflect.VisibleFields(reflect.TypeOf(RoomCallback{})) {
		if f.Type.Kind() != reflect.Func {
			continue
		}
		key, ok := want[f.Name]
		require.True(t, ok, "unclassified callback %s", f.Name)
		args := make([]reflect.Value, f.Type.NumIn())
		for i := range args {
			args[i] = reflect.Zero(f.Type.In(i))
			for _, obj := range []any{rp, local, remote} {
				if reflect.TypeOf(obj).AssignableTo(f.Type.In(i)) {
					args[i] = reflect.ValueOf(obj)
					break
				}
			}
		}
		require.Equal(t, key, callbackKey(f.Name, args), f.Name)
		delete(want, f.Name)
	}
	require.Empty(t, want)
}

func TestCallbackGateReleasesHeldDisconnectPairInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{}
		shutdown, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		reason := make(chan struct{})
		cb := NewRoomCallback()
		cb.OnMetadataChanged = func(string, Participant) { <-shutdown }
		cb.OnDisconnected = func() { close(shutdown); <-release }
		cb.OnDisconnectedWithReason = func(DisconnectionReason) { close(reason) }
		w := g.wrap(cb)
		w.OnMetadataChanged("", nil)
		w.OnDisconnected()
		w.OnDisconnectedWithReason(GetDisconnectionReason(livekit.DisconnectReason_SIGNAL_CLOSE))
		openGateWithoutWaiting(t, g)
		time.Sleep(2 * replayPatience)
		synctest.Wait()
		select {
		case <-shutdown:
		default:
			t.Fatal("disconnect blocked behind metadata")
		}
		select {
		case <-reason:
			t.Fatal("reason overtook disconnect")
		default:
		}
		finish()
		synctest.Wait()
		require.Empty(t, g.running)
		select {
		case <-reason:
		default:
			t.Fatal("missing disconnect reason")
		}
	})
}

// Ordinary Pion readers can arrive before, during or after replay. They must
// wait for their own publish callback. Once started, a reader can run until
// EOF without holding up signals.
func TestCallbackGateReaderWaitsForItsPublication(t *testing.T) {
	for _, when := range []string{"held", "replaying", "open"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &callbackGate{}
				unblockPublish, unblockReader := make(chan struct{}), make(chan struct{})
				finishPublish := sync.OnceFunc(func() { close(unblockPublish) })
				defer finishPublish()
				defer close(unblockReader)
				events := make(chan string, 3)
				cb := NewRoomCallback()
				cb.OnTrackPublished = func(*RemoteTrackPublication, *RemoteParticipant) {
					events <- "publishing"
					<-unblockPublish
					events <- "published"
				}
				cb.OnTrackSubscribed = func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
					events <- "subscribed"
					<-unblockReader
				}
				quality := make(chan struct{}, 1)
				cb.OnConnectionQualityChanged = func(*livekit.ConnectionQualityInfo, Participant) { quality <- struct{}{} }
				r := g.newRoom(cb)
				defer r.engine.Close()
				r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
					Sid: "PA", Identity: "a", Tracks: []*livekit.TrackInfo{{Sid: "TR_A"}},
				}})
				subscribe := func() {
					r.GetParticipantBySID("PA").addSubscribedMediaTrack(&webrtc.TrackRemote{}, "TR_A", nil, nil)
				}
				if when == "held" {
					subscribe()
				}
				openGateWithoutWaiting(t, g)
				if when == "replaying" {
					subscribe()
				}
				time.Sleep(2 * replayPatience)
				synctest.Wait()
				if when == "open" {
					go subscribe()
					synctest.Wait()
				}
				r.OnConnectionQuality([]*livekit.ConnectionQualityInfo{{ParticipantSid: "PA"}})
				synctest.Wait()
				require.Empty(t, quality)
				require.Len(t, events, 1)
				require.Equal(t, "publishing", <-events)
				finishPublish()
				synctest.Wait()
				require.Len(t, events, 2)
				require.Equal(t, "published", <-events)
				require.Equal(t, "subscribed", <-events)
				require.Len(t, quality, 1, "reader blocked the next signal")
				require.Empty(t, g.running)
			})
		})
	}
}
