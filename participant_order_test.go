package lksdk

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
)

type orderRec struct {
	mu     sync.Mutex
	start  time.Time
	events []string
}

func (a *orderRec) add(e string) {
	a.mu.Lock()
	a.events = append(a.events, fmt.Sprintf("%s @%dms", e, time.Since(a.start).Milliseconds()))
	a.mu.Unlock()
}

func (a *orderRec) get() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.events...)
}

func (a *orderRec) names() []string {
	var out []string
	for _, e := range a.get() {
		out = append(out, e[:strings.Index(e, " @")])
	}
	return out
}

func orderPi(sid string, version uint32, tracks ...string) *livekit.ParticipantInfo {
	pi := &livekit.ParticipantInfo{Sid: sid, Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, Version: version}
	for _, tr := range tracks {
		pi.Tracks = append(pi.Tracks, &livekit.TrackInfo{Sid: tr, Type: livekit.TrackType_AUDIO})
	}
	return pi
}

// An app keyed by participant SID: it adds a track to the participant's subscribed set on
// OnTrackSubscribed and drops the participant's state on OnParticipantDisconnected. Its
// OnTrackUnsubscribed takes 1.5 s (finalizing a recording, say). A full reconnect re-adds the
// same SID with the same track. Before the room queued callbacks, it ran the old participant's unsubscribe and disconnect inline
// in OnRestarting, so the new subscribe always came after them.
func TestAFullReconnectReportsTheOldParticipantBeforeTheNewSubscription(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	var mu sync.Mutex
	subscribed := map[string]map[string]bool{}
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) {
			rec.add("disconnect " + rp.SID())
			mu.Lock()
			delete(subscribed, rp.SID())
			mu.Unlock()
		},
		ParticipantCallback: ParticipantCallback{
			OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("published " + pub.SID())
			},
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
				mu.Lock()
				if subscribed[rp.SID()] == nil {
					subscribed[rp.SID()] = map[string]bool{}
				}
				subscribed[rp.SID()][pub.SID()] = true
				mu.Unlock()
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("unsubscribed " + pub.SID())
				time.Sleep(1500 * time.Millisecond)
				mu.Lock()
				delete(subscribed[rp.SID()], pub.SID())
				mu.Unlock()
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)

	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A")})
	<-deliverMediaTrack(room, "PA", "TR_A")
	require.Eventually(t, func() bool { return len(rec.get()) == 3 }, 5*time.Second, time.Millisecond)

	// full reconnect: everyone removed, then re-added from the join response
	room.OnRestarting()
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A")})
	<-deliverMediaTrack(room, "PA", "TR_A")
	time.Sleep(3 * time.Second)

	t.Logf("events %v", rec.get())
	mu.Lock()
	appHas := subscribed["PA"]["TR_A"]
	mu.Unlock()
	rp := room.GetParticipantBySID("PA")
	roomHas := rp != nil && rp.getPublication("TR_A") != nil && rp.getPublication("TR_A").TrackRemote() != nil
	t.Logf("room has TR_A subscribed: %v; app has: %v", roomHas, appHas)
	require.Equal(t, roomHas, appHas, "app's subscribed state differs from the room's")
}

// Two tracks of a participant arrive before its info, so both are deferred. The first's
// OnTrackSubscribed reads the track for its life (examples/echo). The second should still be
// reported subscribed promptly: subscribed callbacks run on goroutines of their own.
func TestDeferredTracksAreReportedSubscribedEachOnItsOwnGoroutine(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		OnDisconnected:         func() { rec.add("room disconnected") },
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
				<-release // ReadRTP loop until the track ends
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)

	<-deliverMediaTrack(room, "PA", "TR_A")
	<-deliverMediaTrack(room, "PA", "TR_B")
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A", "TR_B")})
	time.Sleep(2 * time.Second)
	got := rec.names()
	t.Logf("after 2 s: %v", rec.get())
	// The room disconnects while the first callback still runs, then the track ends.
	room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
	once.Do(func() { close(release) })
	time.Sleep(300 * time.Millisecond)
	t.Logf("after disconnect and release: %v", rec.get())
	n := 0
	for _, e := range got {
		if strings.HasPrefix(e, "subscribed") {
			n++
		}
	}
	require.Equal(t, 2, n, "both deferred tracks should be reported subscribed within 2 s")
}

// A deferred track waiting behind a blocking subscribed callback isn't reported after OnDisconnected.
func TestADeferredTrackIsNotReportedSubscribedAfterOnDisconnected(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	release := make(chan struct{})
	room := NewRoom(&RoomCallback{
		OnDisconnected: func() { rec.add("room disconnected") },
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
				<-release
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)
	<-deliverMediaTrack(room, "PA", "TR_A")
	<-deliverMediaTrack(room, "PA", "TR_B")
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A", "TR_B")})
	require.Eventually(t, func() bool { return len(rec.get()) >= 1 }, 5*time.Second, time.Millisecond)
	room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
	close(release)
	time.Sleep(300 * time.Millisecond)
	names := rec.names()
	t.Logf("events %v", rec.get())
	require.Equal(t, "room disconnected", names[len(names)-1], "a subscribed callback started after OnDisconnected")
}

// A track arrives before its publication; the publication is added and removed between two
// of the room's 50 ms polls. The app was told the track was published and unpublished; it
// should hear nothing more about it (ParticipantCallback: a track unpublished before it's subscribed is
// reported neither subscribed nor unsubscribed).
func TestATrackWhosePublicationCameAndWentBetweenPollsIsNotReportedFailed(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		ParticipantCallback: ParticipantCallback{
			OnTrackPublished:   func(pub *RemoteTrackPublication, rp *RemoteParticipant) { rec.add("published " + pub.SID()) },
			OnTrackUnpublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) { rec.add("unpublished " + pub.SID()) },
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
			},
			OnTrackSubscriptionFailed: func(sid string, rp *RemoteParticipant) { rec.add("subscription failed " + sid) },
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0)})
	done := deliverMediaTrack(room, "PA", "TR_X")
	time.Sleep(10 * time.Millisecond)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 1, "TR_X")})
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 2)})
	select {
	case <-done:
	case <-time.After(7 * time.Second):
	}
	time.Sleep(100 * time.Millisecond)
	t.Logf("events %v", rec.get())
	require.Equal(t, []string{"connect PA", "published TR_X", "unpublished TR_X"}, rec.names())
}

// A leaving participant with three tracks whose subscribed callbacks read them for their
// life. The unsubscribes of one removal
// wait at most a second in all, so a rejoin's connect comes within about a second.
func TestALeaveHoldsTheQueueASecondInAllNotPerTrack(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	room := NewRoom(&RoomCallback{
		OnParticipantConnected:    func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) { rec.add("disconnect " + rp.SID()) },
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
				<-release
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("unsubscribed " + pub.SID())
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A", "TR_B", "TR_C")})
	deliverMediaTrack(room, "PA", "TR_A")
	deliverMediaTrack(room, "PA", "TR_B")
	deliverMediaTrack(room, "PA", "TR_C")
	require.Eventually(t, func() bool { return len(rec.get()) == 4 }, 5*time.Second, time.Millisecond)
	start := time.Now()
	// rejoin under the same identity
	pb := orderPi("PB", 0)
	pb.JoinedAtMs = 2000
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{pb})
	require.Eventually(t, func() bool { return len(rec.get()) == 9 }, 10*time.Second, time.Millisecond)
	t.Logf("events %v", rec.get())
	t.Logf("new participant's connect after %v", time.Since(start).Round(time.Millisecond))
	require.Less(t, time.Since(start), unsubscribedWait+500*time.Millisecond)
}

// Callbacks that call back into the room while updates, media tracks and unsubscribe waits
// are in flight: Disconnect from an unsubscribe and a subscribed callback, room reads
// everywhere. Fails on a hang.
func TestCallbacksThatCallBackIntoTheRoomDontDeadlock(t *testing.T) {
	for trial := 0; trial < 20; trial++ {
		var room *Room
		room = NewRoom(&RoomCallback{
			OnParticipantConnected: func(rp *RemoteParticipant) {
				_ = room.GetRemoteParticipants()
				_ = rp.TrackPublications()
			},
			OnParticipantDisconnected: func(rp *RemoteParticipant) { _ = room.GetParticipantBySID(rp.SID()) },
			ParticipantCallback: ParticipantCallback{
				OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
					_ = room.GetRemoteParticipants()
					_ = pub.TrackRemote()
				},
				OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
					_ = rp.TrackPublications()
					_ = room.GetParticipantByIdentity(rp.Identity())
					if trial%4 == 1 && pub.SID() == "TR_B" {
						room.Disconnect()
					}
					time.Sleep(time.Duration(trial%3) * 300 * time.Millisecond)
				},
				OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
					_ = room.GetRemoteParticipants()
					if trial%4 == 2 {
						room.Disconnect()
					}
				},
			},
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A", "TR_B")})
			a := deliverMediaTrack(room, "PA", "TR_A")
			b := deliverMediaTrack(room, "PA", "TR_B")
			c := deliverMediaTrack(room, "PA", "TR_C")
			time.Sleep(20 * time.Millisecond)
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 1, "TR_B", "TR_C")})
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 2, "TR_C")})
			if trial%2 == 0 {
				room.OnRestarting()
				room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_C")})
			} else {
				room.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_DISCONNECTED}})
			}
			<-a
			<-b
			<-c
		}()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("trial %d hung", trial)
		}
		room.Disconnect()
		room.engine.Close()
	}
}

// No slow app code: the old participant's two tracks are read for their life
// (examples/echo) and don't end within a second of the rejoin. An app keyed by identity adds on
// OnTrackSubscribed and drops the identity's state on OnParticipantDisconnected.
func TestARejoinReportsTheOldParticipantBeforeTheNewSubscription(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var mu sync.Mutex
	subscribed := map[string]map[string]bool{}
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) {
			rec.add("disconnect " + rp.SID())
			mu.Lock()
			delete(subscribed, rp.Identity())
			mu.Unlock()
		},
		ParticipantCallback: ParticipantCallback{
			OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) { rec.add("published " + pub.SID()) },
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID() + " " + rp.SID())
				mu.Lock()
				if subscribed[rp.Identity()] == nil {
					subscribed[rp.Identity()] = map[string]bool{}
				}
				subscribed[rp.Identity()][pub.SID()] = true
				mu.Unlock()
				if rp.SID() == "PA" {
					<-release // ReadRTP until the track ends
				}
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("unsubscribed " + pub.SID())
				mu.Lock()
				delete(subscribed[rp.Identity()], pub.SID())
				mu.Unlock()
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A1", "TR_A2")})
	deliverMediaTrack(room, "PA", "TR_A1")
	deliverMediaTrack(room, "PA", "TR_A2")
	require.Eventually(t, func() bool { return len(rec.get()) == 5 }, 5*time.Second, time.Millisecond)
	pb := orderPi("PB", 0, "TR_B1")
	pb.JoinedAtMs = 2000
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{pb})
	<-deliverMediaTrack(room, "PB", "TR_B1")
	time.Sleep(2500 * time.Millisecond)
	t.Logf("events %v", rec.get())
	mu.Lock()
	appHas := subscribed["dev-1"]["TR_B1"]
	mu.Unlock()
	require.True(t, appHas, "the app lost the new participant's subscribed track")
}

// A full reconnect queues each of a participant's removal callbacks on its own, so once the room
// disconnects, those not yet run are dropped: here OnParticipantDisconnected, behind an
// OnTrackUnsubscribed still running.
func TestAFullReconnectsRemovalCallbacksAreDroppedOneByOneOnDisconnect(t *testing.T) {
	rec := &orderRec{start: time.Now()}
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	room := NewRoom(&RoomCallback{
		OnParticipantConnected:    func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) { rec.add("disconnect " + rp.SID()) },
		OnDisconnected:            func() { rec.add("room disconnected") },
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("subscribed " + pub.SID())
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				rec.add("unsubscribed " + pub.SID())
				<-release
			},
		},
	})
	room.SetLogger(protoLogger.NewTestLogger(t))
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0, "TR_A")})
	<-deliverMediaTrack(room, "PA", "TR_A")
	require.Eventually(t, func() bool { return len(rec.get()) == 2 }, 5*time.Second, time.Millisecond)

	room.OnRestarting()
	require.Eventually(t, func() bool { return len(rec.get()) == 3 }, 5*time.Second, time.Millisecond)
	room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
	once.Do(func() { close(release) })
	time.Sleep(300 * time.Millisecond)
	t.Logf("events %v", rec.get())
	require.Equal(t, []string{"connect PA", "subscribed TR_A", "unsubscribed TR_A", "room disconnected"}, rec.names())
}

// A track whose publication never arrives is reported failed on its participant's queue: after the
// callbacks queued before it, and not at all once the room disconnects while it waits there.
func TestASubscriptionFailureIsQueuedInOrderAndDroppedOnDisconnect(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect=%v", disconnect), func(t *testing.T) {
			rec := &orderRec{start: time.Now()}
			release := make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			room := NewRoom(&RoomCallback{
				OnParticipantConnected: func(rp *RemoteParticipant) { rec.add("connect " + rp.SID()) },
				OnDisconnected:         func() { rec.add("room disconnected") },
				ParticipantCallback: ParticipantCallback{
					OnMetadataChanged: func(_ string, p Participant) {
						rec.add("metadata")
						<-release
						rec.add("metadata done")
					},
					OnTrackSubscriptionFailed: func(sid string, rp *RemoteParticipant) { rec.add("failed " + sid) },
				},
			})
			room.SetLogger(protoLogger.NewTestLogger(t))
			t.Cleanup(room.engine.Close)
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{orderPi("PA", 0)})
			done := deliverMediaTrack(room, "PA", "TR_X")
			// the queue is held from before the failure's deadline until after it
			time.Sleep(publicationWait - 500*time.Millisecond)
			pi := orderPi("PA", 1)
			pi.Metadata = "m"
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{pi})
			requireClosed(t, done, "the track's wait")
			if disconnect {
				room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
			}
			once.Do(func() { close(release) })
			time.Sleep(300 * time.Millisecond)
			t.Logf("events %v", rec.get())
			want := []string{"connect PA", "metadata", "metadata done", "failed TR_X"}
			if disconnect {
				want = []string{"connect PA", "metadata", "room disconnected", "metadata done"}
			}
			require.Equal(t, want, rec.names())
		})
	}
}
