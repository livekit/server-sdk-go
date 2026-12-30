package lksdk

import (
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"

	"github.com/livekit/server-sdk-go/v2/datatrack"
)

type rejoinRoom struct {
	*Room
	connected, disconnected, unpublished chan *RemoteParticipant
}

func newRejoinRoom(t *testing.T) *rejoinRoom {
	r := &rejoinRoom{
		connected:    make(chan *RemoteParticipant, 4),
		disconnected: make(chan *RemoteParticipant, 4),
		unpublished:  make(chan *RemoteParticipant, 4),
	}
	r.Room = NewRoom(&RoomCallback{
		OnParticipantConnected:    func(rp *RemoteParticipant) { r.connected <- rp },
		OnParticipantDisconnected: func(rp *RemoteParticipant) { r.disconnected <- rp },
		ParticipantCallback: ParticipantCallback{
			OnDataTrackUnpublished: func(_ *datatrack.RemoteTrack, rp *RemoteParticipant) { r.unpublished <- rp },
		},
	})
	t.Cleanup(r.engine.Close)
	return r
}

func (r *rejoinRoom) update(sid string, state livekit.ParticipantInfo_State, dataTracks ...*livekit.DataTrackInfo) {
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: sid, Identity: "dev-1", State: state, DataTracks: dataTracks}})
}

func receive(t *testing.T, ch chan *RemoteParticipant, what string) *RemoteParticipant {
	t.Helper()
	select {
	case rp := <-ch:
		return rp
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
		return nil
	}
}

func requireNone(t *testing.T, ch chan *RemoteParticipant, what string) {
	t.Helper()
	select {
	case rp := <-ch:
		t.Fatalf("unexpected %s for %s", what, rp.SID())
	case <-time.After(200 * time.Millisecond):
	}
}

func drain(chs ...chan *RemoteParticipant) {
	time.Sleep(200 * time.Millisecond)
	for _, ch := range chs {
		for len(ch) > 0 {
			<-ch
		}
	}
}

// A participant that rejoins under the same identity is a new participant: the old one
// disconnects and the new one connects.
func TestRejoinUnderTheSameIdentityDisconnectsTheOldParticipant(t *testing.T) {
	room := newRejoinRoom(t)
	room.update("PA_old", livekit.ParticipantInfo_ACTIVE)
	require.Equal(t, "PA_old", receive(t, room.connected, "connect").SID())

	room.update("PA_new", livekit.ParticipantInfo_ACTIVE)

	old := receive(t, room.disconnected, "disconnect for the old participant")
	require.Equal(t, "PA_old", old.SID())
	require.Equal(t, livekit.DisconnectReason_DUPLICATE_IDENTITY, old.DisconnectReason())
	require.Equal(t, "PA_new", receive(t, room.connected, "connect for the new participant").SID())
	require.Nil(t, room.GetParticipantBySID("PA_old"))
	require.Equal(t, "PA_new", room.GetParticipantByIdentity("dev-1").SID())
}

// A disconnect for the old participant that arrives after the new one joined leaves the new
// participant and its data tracks in place.
func TestStaleDisconnectKeepsTheRejoinedParticipant(t *testing.T) {
	room := newRejoinRoom(t)
	room.update("PA_old", livekit.ParticipantInfo_ACTIVE)
	room.update("PA_new", livekit.ParticipantInfo_ACTIVE, &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"})
	drain(room.connected, room.disconnected)

	room.update("PA_old", livekit.ParticipantInfo_DISCONNECTED)

	requireNone(t, room.disconnected, "disconnect")
	requireNone(t, room.unpublished, "data track unpublish")
	rp := room.GetParticipantByIdentity("dev-1")
	require.NotNil(t, rp)
	require.Equal(t, "PA_new", rp.SID())
	require.Same(t, rp, room.GetParticipantBySID("PA_new"))
}

// Against a server: a second connection under a connected identity replaces the first, and a
// room watching them sees the first leave and the second join.
func TestServerRejoinUnderTheSameIdentityFiresEvents(t *testing.T) {
	connected := make(chan *RemoteParticipant, 4)
	disconnected := make(chan *RemoteParticipant, 4)
	cb := NewRoomCallback()
	cb.OnParticipantConnected = func(rp *RemoteParticipant) { connected <- rp }
	cb.OnParticipantDisconnected = func(rp *RemoteParticipant) { disconnected <- rp }
	watcher, err := createAgent(t.Name(), cb, "watcher")
	require.NoError(t, err)
	defer watcher.Disconnect()

	first, err := createAgent(t.Name(), NewRoomCallback(), "dev-1")
	require.NoError(t, err)
	defer first.Disconnect()
	require.Equal(t, first.LocalParticipant.SID(), receive(t, connected, "connect").SID())

	second, err := createAgent(t.Name(), NewRoomCallback(), "dev-1")
	require.NoError(t, err)
	defer second.Disconnect()

	old := receive(t, disconnected, "disconnect for the first connection")
	require.Equal(t, first.LocalParticipant.SID(), old.SID())
	require.Equal(t, second.LocalParticipant.SID(), receive(t, connected, "connect for the second connection").SID())
}

// eventRoom records participant and data track events in the order the callbacks run.
type eventRoom struct {
	*Room
	mu     sync.Mutex
	events []string
	tracks map[string]*datatrack.RemoteTrack
	// gate, if set, holds each disconnect callback until it is closed
	gate chan struct{}
	// holds holds each callback whose event starts with a key, before it's recorded, until the
	// channel is closed
	holds map[string]chan struct{}
}

func newEventRoom(t *testing.T) *eventRoom {
	r := &eventRoom{tracks: make(map[string]*datatrack.RemoteTrack)}
	r.Room = NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { r.add("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) {
			r.add("disconnect " + rp.SID())
			if r.gate != nil {
				<-r.gate
			}
		},
		ParticipantCallback: ParticipantCallback{
			OnDataTrackPublished: func(tr *datatrack.RemoteTrack, rp *RemoteParticipant) {
				r.mu.Lock()
				r.tracks[rp.SID()] = tr
				r.mu.Unlock()
				r.add("published " + string(tr.Info().SID) + " " + rp.SID())
			},
			OnDataTrackUnpublished: func(tr *datatrack.RemoteTrack, rp *RemoteParticipant) {
				r.add("unpublished " + string(tr.Info().SID) + " " + rp.SID())
			},
		},
	})
	t.Cleanup(r.engine.Close)
	return r
}

func (r *eventRoom) add(e string) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

// hold makes each callback whose event starts with prefix wait, before it's recorded, until
// release is called.
func (r *eventRoom) hold(prefix string) (release func()) {
	ch := make(chan struct{})
	r.mu.Lock()
	if r.holds == nil {
		r.holds = make(map[string]chan struct{})
	}
	r.holds[prefix] = ch
	r.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// record waits out any hold on the event, then records it.
func (r *eventRoom) record(e string) {
	r.mu.Lock()
	var holds []chan struct{}
	for prefix, ch := range r.holds {
		if strings.HasPrefix(e, prefix) {
			holds = append(holds, ch)
		}
	}
	r.mu.Unlock()
	for _, ch := range holds {
		<-ch
	}
	r.add(e)
}

func (r *eventRoom) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func (r *eventRoom) track(sid string) *datatrack.RemoteTrack {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tracks[sid]
}

func (r *eventRoom) update(pis ...*livekit.ParticipantInfo) {
	for _, pi := range pis {
		pi.Identity = "dev-1"
	}
	r.OnParticipantUpdate(pis)
}

// requireEvents checks the participant and data track events together, in order: an identity's
// callbacks of both kinds run in order.
func (r *eventRoom) requireEvents(t *testing.T, want ...string) {
	t.Helper()
	require.Eventually(t, func() bool { return len(r.get()) >= len(want) }, 5*time.Second, 5*time.Millisecond,
		"events %v, want %v", r.get(), want)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, want, r.get())
}

func active(sid string, joinedAtMs int64, dataTracks ...*livekit.DataTrackInfo) *livekit.ParticipantInfo {
	return &livekit.ParticipantInfo{Sid: sid, State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: joinedAtMs, DataTracks: dataTracks}
}

func gone(sid string) *livekit.ParticipantInfo {
	return &livekit.ParticipantInfo{Sid: sid, State: livekit.ParticipantInfo_DISCONNECTED}
}

// An update from a participant a rejoin replaced, such as a metadata change sent before the
// rejoin, is stale: it doesn't bring the old participant back, and its later disconnect leaves the
// new one in place.
func TestStaleUpdateFromAReplacedParticipantIsIgnored(t *testing.T) {
	r := newEventRoom(t)
	r.update(active("PA", 0))
	r.update(active("PB", 0))
	stale := active("PA", 0)
	stale.Metadata = "late"
	r.update(stale)
	r.update(gone("PA"))

	r.requireEvents(t, "connect PA", "disconnect PA", "connect PB")
	rp := r.GetParticipantByIdentity("dev-1")
	require.NotNil(t, rp)
	require.Equal(t, "PB", rp.SID())
	r.lock.RLock()
	require.Empty(t, r.replacedSIDs, "a replaced SID is kept after its disconnect")
	r.lock.RUnlock()
}

// An update for a participant that joined before the identity's current one is ignored, data
// tracks included, even when that SID was never seen.
func TestUpdateFromAnEarlierJoinIsIgnored(t *testing.T) {
	r := newEventRoom(t)
	r.update(active("PB", 2000))
	r.update(active("PA", 1000, &livekit.DataTrackInfo{Sid: "DTR_A", PubHandle: 1, Name: "d"}))

	r.requireEvents(t, "connect PB")
	require.Equal(t, "PB", r.GetParticipantByIdentity("dev-1").SID())
}

// A rejoin reports the old participant's disconnect before the new one's connect: the connect
// waits while the disconnect callback runs.
func TestRejoinReportsTheDisconnectBeforeTheConnect(t *testing.T) {
	for name, second := range map[string][]*livekit.ParticipantInfo{
		"rejoin":         {active("PB", 0)},
		"leave and join": {gone("PA"), active("PB", 0)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEventRoom(t)
			r.update(active("PA", 0))
			r.requireEvents(t, "connect PA")
			r.gate = make(chan struct{})
			r.update(second...)
			r.requireEvents(t, "connect PA", "disconnect PA")
			close(r.gate)
			r.requireEvents(t, "connect PA", "disconnect PA", "connect PB")
		})
	}
}

// A data track the rejoined participant carries over (same publication handle) stays the same
// track, and is reported as published by the new participant; one it doesn't carry over is
// reported unpublished by the old participant.
func TestRejoinReportsDataTracksAgainstTheNewParticipant(t *testing.T) {
	t.Run("carried over", func(t *testing.T) {
		r := newEventRoom(t)
		r.update(active("PA", 0, &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}))
		r.requireEvents(t, "connect PA", "published DTR_1 PA")
		tr := r.track("PA")

		r.update(active("PB", 0, &livekit.DataTrackInfo{Sid: "DTR_2", PubHandle: 1, Name: "d"}))
		r.requireEvents(t, "connect PA", "published DTR_1 PA", "disconnect PA", "connect PB", "published DTR_2 PB")
		require.Same(t, tr, r.track("PB"))
		require.True(t, tr.IsPublished())
	})
	t.Run("not carried over", func(t *testing.T) {
		r := newEventRoom(t)
		r.update(active("PA", 0, &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}))
		r.requireEvents(t, "connect PA", "published DTR_1 PA")

		r.update(active("PB", 0, &livekit.DataTrackInfo{Sid: "DTR_2", PubHandle: 2, Name: "d"}))
		r.requireEvents(t, "connect PA", "published DTR_1 PA", "disconnect PA", "connect PB", "published DTR_2 PB", "unpublished DTR_1 PA")
	})
}

// A carried-over data track is reported for the new participant only after the old one's
// disconnect and the new one's connect: while the disconnect callback runs, nothing else about
// the identity is reported.
func TestRejoinReportsACarriedOverDataTrackAfterTheConnect(t *testing.T) {
	r := newEventRoom(t)
	r.update(active("PA", 1000, &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}))
	r.requireEvents(t, "connect PA", "published DTR_1 PA")
	r.gate = make(chan struct{})
	r.update(active("PB", 2000, &livekit.DataTrackInfo{Sid: "DTR_2", PubHandle: 1, Name: "d"}))
	r.requireEvents(t, "connect PA", "published DTR_1 PA", "disconnect PA")
	close(r.gate)
	r.requireEvents(t, "connect PA", "published DTR_1 PA", "disconnect PA", "connect PB", "published DTR_2 PB")
}

// The same order without holding any callback, over many rejoins.
func TestRejoinDataTrackAndParticipantEventsStayInOrder(t *testing.T) {
	for i := range 200 {
		var mu sync.Mutex
		var evs []string
		add := func(s string) { mu.Lock(); evs = append(evs, s); mu.Unlock() }
		count := func() int { mu.Lock(); defer mu.Unlock(); return len(evs) }
		r := NewRoom(&RoomCallback{
			OnParticipantConnected:    func(rp *RemoteParticipant) { add("connect " + rp.SID()) },
			OnParticipantDisconnected: func(rp *RemoteParticipant) { add("disconnect " + rp.SID()) },
			ParticipantCallback: ParticipantCallback{
				OnDataTrackPublished: func(_ *datatrack.RemoteTrack, rp *RemoteParticipant) { add("published " + rp.SID()) },
			},
		})
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Identity: "dev", Sid: "PA", State: livekit.ParticipantInfo_ACTIVE,
			JoinedAtMs: 1000, DataTracks: []*livekit.DataTrackInfo{{Sid: "DTR_1", PubHandle: 1, Name: "d"}},
		}})
		require.Eventually(t, func() bool { return count() == 2 }, 5*time.Second, time.Millisecond)
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Identity: "dev", Sid: "PB", State: livekit.ParticipantInfo_ACTIVE,
			JoinedAtMs: 2000, DataTracks: []*livekit.DataTrackInfo{{Sid: "DTR_2", PubHandle: 1, Name: "d"}},
		}})
		require.Eventually(t, func() bool { return count() == 5 }, 5*time.Second, time.Millisecond)
		mu.Lock()
		got := fmt.Sprint(evs)
		mu.Unlock()
		require.Equal(t, "[connect PA published PA disconnect PA connect PB published PB]", got, "run %d", i)
		r.engine.Close()
	}
}

// One participant's connect callback can wait for another participant's, as an app pairing two
// participants might: callbacks for different identities don't queue behind each other.
func TestAConnectCallbackCanWaitForAnotherParticipants(t *testing.T) {
	bConnected := make(chan struct{})
	aSawB := make(chan bool, 1)
	r := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			switch rp.Identity() {
			case "a":
				select {
				case <-bConnected:
					aSawB <- true
				case <-time.After(2 * time.Second):
					aSawB <- false
				}
			case "b":
				close(bConnected)
			}
		},
	})
	t.Cleanup(r.engine.Close)
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: "a", Sid: "PA", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1}})
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: "b", Sid: "PB", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 2}})
	require.True(t, <-aSawB, "b's connect callback never ran while a's was running")
}

// A slow callback for one participant doesn't delay another participant's.
func TestASlowCallbackDoesntDelayOtherParticipants(t *testing.T) {
	var mu sync.Mutex
	at := map[string]time.Duration{}
	start := time.Now()
	r := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			mu.Lock()
			at[rp.Identity()] = time.Since(start)
			mu.Unlock()
			if rp.Identity() == "slow" {
				time.Sleep(1500 * time.Millisecond)
			}
		},
	})
	t.Cleanup(r.engine.Close)
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: "slow", Sid: "PS", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1}})
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: "other", Sid: "PO", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 2}})
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(at) == 2 }, 5*time.Second, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Less(t, at["other"], 500*time.Millisecond, "other's connect waited for slow's callback: %v", at)
}

// Each identity's goroutine exits once its queue is empty, including after a callback calls back
// into the room.
func TestParticipantEventQueuesEmptyOut(t *testing.T) {
	var r *Room
	done := make(chan struct{}, 64)
	r = NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			_ = r.GetRemoteParticipants()
			_ = r.GetParticipantByIdentity(rp.Identity())
			done <- struct{}{}
		},
		OnParticipantDisconnected: func(*RemoteParticipant) { done <- struct{}{} },
	})
	t.Cleanup(r.engine.Close)
	for i := range 8 {
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: fmt.Sprintf("p%d", i), Sid: fmt.Sprintf("P%d", i), State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: int64(i + 1)}})
	}
	for i := range 8 {
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Identity: fmt.Sprintf("p%d", i), Sid: fmt.Sprintf("P%d", i), State: livekit.ParticipantInfo_DISCONNECTED}})
	}
	for i := range 16 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("callback %d never ran", i)
		}
	}
	require.Eventually(t, func() bool {
		r.eventsLock.Lock()
		defer r.eventsLock.Unlock()
		return len(r.participantEvents) == 0
	}, 2*time.Second, 5*time.Millisecond)
}

// mediaRoom records participant, media track, metadata and attribute events in the order the
// callbacks run. gate, if set, holds each disconnect callback until it's closed.
func newMediaRoom(t *testing.T) (*eventRoom, func(chan struct{})) {
	r := &eventRoom{tracks: make(map[string]*datatrack.RemoteTrack)}
	var gateMu sync.Mutex
	var gate chan struct{}
	r.Room = NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) { r.record("connect " + rp.SID()) },
		OnParticipantDisconnected: func(rp *RemoteParticipant) {
			r.record("disconnect " + rp.SID())
			gateMu.Lock()
			g := gate
			gateMu.Unlock()
			if g != nil {
				<-g
			}
		},
		ParticipantCallback: ParticipantCallback{
			OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
				r.record("published " + pub.SID() + " " + rp.SID())
			},
			OnTrackUnpublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
				r.record("unpublished " + pub.SID() + " " + rp.SID())
			},
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				r.record("subscribed " + pub.SID() + " " + rp.SID())
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
				r.record("unsubscribed " + pub.SID() + " " + rp.SID())
			},
			OnTrackSubscriptionFailed: func(sid string, rp *RemoteParticipant) {
				r.record("subscription failed " + sid + " " + rp.SID())
			},
			OnTrackMuted: func(pub TrackPublication, p Participant) {
				r.record("muted " + pub.SID() + " " + p.SID())
			},
			OnMetadataChanged: func(old string, p Participant) {
				r.record(fmt.Sprintf("metadata from %q %s", old, p.SID()))
			},
			OnAttributesChanged: func(changed map[string]string, p Participant) {
				r.record(fmt.Sprintf("attributes %v %s", changed, p.SID()))
			},
		},
	})
	t.Cleanup(r.engine.Close)
	return r, func(g chan struct{}) {
		gateMu.Lock()
		gate = g
		gateMu.Unlock()
	}
}

// deliverMediaTrack hands the room a subscribed media track, as pion does on a goroutine of its
// own, and returns a channel that's closed once the room has handled it.
func deliverMediaTrack(r *Room, participantID, trackID string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.onMediaTrack(livekit.ParticipantID(participantID), livekit.TrackID(trackID), func(p *RemoteParticipant) {
			p.addSubscribedMediaTrack(&webrtc.TrackRemote{}, trackID, nil)
		})
	}()
	return done
}

func requireClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never finished", what)
	}
}

func audioTrack(sid string, muted bool) *livekit.TrackInfo {
	return &livekit.TrackInfo{Sid: sid, Type: livekit.TrackType_AUDIO, Muted: muted}
}

func withMedia(pi *livekit.ParticipantInfo, metadata string, tracks ...*livekit.TrackInfo) *livekit.ParticipantInfo {
	pi.Metadata = metadata
	pi.Tracks = tracks
	return pi
}

// After a rejoin, the new participant's media tracks, metadata and attributes are reported after
// the old participant's disconnect, and before the new one's connect, so an app that keys its
// state by identity and clears it on the disconnect keeps them. A later update for the new
// participant is reported after them, even while the disconnect callback is still running.
func TestRejoinReportsTheNewParticipantsTracksAndMetadataAfterTheOldOnesDisconnect(t *testing.T) {
	r, setGate := newMediaRoom(t)
	r.update(withMedia(active("PA", 1000), "", &livekit.TrackInfo{Sid: "TR_A", Type: livekit.TrackType_AUDIO}))
	r.requireEvents(t, "published TR_A PA", "connect PA")

	gate := make(chan struct{})
	setGate(gate)
	pb := withMedia(active("PB", 2000), "m1", &livekit.TrackInfo{Sid: "TR_B", Type: livekit.TrackType_AUDIO})
	pb.Attributes = map[string]string{"k": "v"}
	pb.Version = 1
	r.update(pb)
	later := withMedia(active("PB", 2000), "m2",
		&livekit.TrackInfo{Sid: "TR_B", Type: livekit.TrackType_AUDIO, Muted: true},
		&livekit.TrackInfo{Sid: "TR_C", Type: livekit.TrackType_VIDEO})
	later.Attributes = map[string]string{"k": "v"}
	later.Version = 2
	r.update(later)
	r.requireEvents(t, "published TR_A PA", "connect PA", "disconnect PA")

	close(gate)
	r.requireEvents(t, "published TR_A PA", "connect PA", "disconnect PA",
		`metadata from "" PB`, "attributes map[k:v] PB", "published TR_B PB", "connect PB",
		`metadata from "m1" PB`, "muted TR_B PB", "published TR_C PB")
}

// A media track subscription that arrived before its participant's info is reported subscribed
// after the participant's connect and the track's publish.
func TestADeferredSubscriptionIsReportedAfterThePublish(t *testing.T) {
	r, setGate := newMediaRoom(t)
	r.update(active("PA", 1000))
	r.requireEvents(t, "connect PA")
	r.deferParticipantUpdate("PB", "TR_B", func(rp *RemoteParticipant) { r.add("subscribed TR_B " + rp.SID()) })

	gate := make(chan struct{})
	setGate(gate)
	r.update(withMedia(active("PB", 2000), "", &livekit.TrackInfo{Sid: "TR_B", Type: livekit.TrackType_AUDIO}))
	r.requireEvents(t, "connect PA", "disconnect PA")
	close(gate)
	r.requireEvents(t, "connect PA", "disconnect PA", "published TR_B PB", "connect PB", "subscribed TR_B PB")
}

// After a full reconnect, which re-adds each participant as a new object under the same SID, a
// data track unpublish is reported against the participant now in the room, so a callback the app
// set on it when it connected runs.
func TestAnUnpublishAfterAFullReconnectReportsTheCurrentParticipant(t *testing.T) {
	ownCallback := make(chan *RemoteParticipant, 2)
	roomCallback := make(chan *RemoteParticipant, 2)
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			rp.Callback.OnDataTrackUnpublished = func(*datatrack.RemoteTrack, *RemoteParticipant) { ownCallback <- rp }
		},
		ParticipantCallback: ParticipantCallback{
			OnDataTrackUnpublished: func(_ *datatrack.RemoteTrack, rp *RemoteParticipant) { roomCallback <- rp },
		},
	})
	t.Cleanup(room.engine.Close)

	pa := func(dataTracks ...*livekit.DataTrackInfo) []*livekit.ParticipantInfo {
		return []*livekit.ParticipantInfo{{Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, DataTracks: dataTracks}}
	}
	dt := &livekit.DataTrackInfo{Sid: "DTR_1", PubHandle: 1, Name: "d"}
	room.OnParticipantUpdate(pa(dt))
	require.Eventually(t, func() bool { return room.GetParticipantByIdentity("dev-1") != nil }, 5*time.Second, time.Millisecond)
	before := room.GetParticipantByIdentity("dev-1")

	// what OnRestarting and OnRestarted do with the remote participants
	room.OnRestarting()
	room.OnParticipantUpdate(pa(dt))
	room.remoteDataTracks.HandleParticipantSnapshot(pa(dt), room.LocalParticipant.Identity())
	after := room.GetParticipantByIdentity("dev-1")
	require.NotSame(t, before, after)

	room.OnParticipantUpdate(pa())
	require.Same(t, after, receive(t, roomCallback, "room OnDataTrackUnpublished"),
		"the room callback got the participant from before the reconnect")
	require.Same(t, after, receive(t, ownCallback, "the current participant's OnDataTrackUnpublished"))
	requireNone(t, ownCallback, "a second OnDataTrackUnpublished")
}

// A media track pion delivers while the participant's callbacks are held up is reported
// subscribed after the callbacks queued before it, its publish included.
func TestAMediaTrackIsReportedSubscribedAfterItsPublish(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
	r.requireEvents(t, "published TR_A PA", "connect PA")

	release := r.hold("muted")
	pa := withMedia(active("PA", 1000), "", audioTrack("TR_A", true), audioTrack("TR_B", false))
	pa.Version = 1
	r.update(pa)
	delivered := deliverMediaTrack(r.Room, "PA", "TR_B")
	time.Sleep(50 * time.Millisecond)
	release()
	requireClosed(t, delivered, "the media track")
	r.requireEvents(t, "published TR_A PA", "connect PA", "muted TR_A PA", "published TR_B PA", "subscribed TR_B PA")
}

// eventsOf returns the recorded events about one participant.
func (r *eventRoom) eventsOf(sid string) []string {
	var out []string
	for _, e := range r.get() {
		if strings.HasSuffix(e, " "+sid) {
			out = append(out, e)
		}
	}
	return out
}

// A media track pion delivers as soon as its publication is in the room's state, while the update
// that added it is still being applied to other participants, is reported subscribed after the
// publish: the update's callbacks are queued before the track can take its place.
func TestAMediaTrackSeenMidUpdateIsReportedSubscribedAfterItsPublish(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	for trial := 0; trial < 5; trial++ {
		r, _ := newMediaRoom(t)
		r.update(active("PA", 1000))
		r.requireEvents(t, "connect PA")
		rp := r.GetParticipantBySID("PA")

		pa := withMedia(active("PA", 1000), "", audioTrack("TR_X", false))
		pa.Identity = "dev-1"
		pa.Version = 1
		pis := []*livekit.ParticipantInfo{pa}
		for i, n := 0, 200+rng.Intn(300); i < n; i++ {
			pis = append(pis, &livekit.ParticipantInfo{
				Sid: fmt.Sprintf("PO_%d", i), Identity: fmt.Sprintf("other-%d", i),
				State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
			})
		}
		delivered := make(chan (<-chan struct{}), 1)
		go func() {
			for rp.getPublication("TR_X") == nil {
				runtime.Gosched()
			}
			delivered <- deliverMediaTrack(r.Room, "PA", "TR_X")
		}()
		r.OnParticipantUpdate(pis)
		requireClosed(t, <-delivered, "the media track")
		want := []string{"connect PA", "published TR_X PA", "subscribed TR_X PA"}
		require.Eventually(t, func() bool { return len(r.eventsOf("PA")) >= len(want) }, 5*time.Second, time.Millisecond,
			"trial %d: events %v", trial, r.eventsOf("PA"))
		require.Equal(t, want, r.eventsOf("PA"), "trial %d", trial)
	}
}

// A callback the app sets on a participant when it connects is told the participant's tracks are
// subscribed. Its initial tracks are reported published before the connect, so it isn't told of
// those.
func TestACallbackSetOnConnectIsToldOfSubscribedTracks(t *testing.T) {
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	room := NewRoom(&RoomCallback{
		OnParticipantConnected: func(rp *RemoteParticipant) {
			time.Sleep(20 * time.Millisecond) // the app's setup
			rp.Callback.OnTrackPublished = func(pub *RemoteTrackPublication, _ *RemoteParticipant) {
				record("published " + pub.SID())
			}
			rp.Callback.OnTrackSubscribed = func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
				record("subscribed " + pub.SID())
			}
		},
	})
	t.Cleanup(room.engine.Close)

	room.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
		Sid: "PB", Identity: "dev-2", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
	}, "", audioTrack("TR_B", false))})
	time.Sleep(5 * time.Millisecond)
	requireClosed(t, deliverMediaTrack(room, "PB", "TR_B"), "the media track")
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"subscribed TR_B"}, events)
}

// A participant that leaves while its earlier callbacks are held up is told its tracks are
// unsubscribed after those callbacks, and before its disconnect.
func TestALeavingParticipantsTracksAreReportedUnsubscribedInOrder(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
	requireClosed(t, deliverMediaTrack(r.Room, "PA", "TR_A"), "the media track")
	r.requireEvents(t, "published TR_A PA", "connect PA", "subscribed TR_A PA")

	release := r.hold("metadata")
	pa := withMedia(active("PA", 1000), "m1", audioTrack("TR_A", false))
	pa.Version = 1
	r.update(pa)
	r.update(gone("PA"))
	time.Sleep(50 * time.Millisecond)
	release()
	r.requireEvents(t, "published TR_A PA", "connect PA", "subscribed TR_A PA",
		`metadata from "" PA`, "unsubscribed TR_A PA", "disconnect PA")
}

// A media track subscription that arrived before its participant's info, for a track unpublished,
// or a participant that leaves, before its callbacks reach the subscription, is dropped: the app
// is told of neither the subscription nor a failure.
func TestADeferredSubscriptionForATrackGoneSinceIsDropped(t *testing.T) {
	for _, leave := range []bool{false, true} {
		t.Run(fmt.Sprintf("leave=%v", leave), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _ := newMediaRoom(t)
				requireClosed(t, deliverMediaTrack(r.Room, "PB", "TR_B"), "the deferred media track")

				// Later updates can run during connect. Record its entry before blocking
				// so the subscription stays deferred until the track is gone.
				resume := make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				connected := r.callback.OnParticipantConnected
				r.callback.OnParticipantConnected = func(p *RemoteParticipant) {
					connected(p)
					<-resume
				}
				r.update(withMedia(active("PB", 1000), "", audioTrack("TR_B", false)))
				synctest.Wait()
				want := []string{"published TR_B PB", "connect PB"}
				require.Equal(t, want, r.get())

				if leave {
					r.update(gone("PB"))
				} else {
					pb := active("PB", 1000)
					pb.Version = 1
					r.update(pb)
					want = append(want, "unpublished TR_B PB")
				}
				synctest.Wait()
				require.Equal(t, want, r.get())
				release()
				if leave {
					want = append(want, "disconnect PB")
				}
				synctest.Wait()
				require.Equal(t, want, r.get())
				time.Sleep(publicationWait + time.Second)
				synctest.Wait()
				require.Equal(t, want, r.get())
			})
		})
	}
}

// Once the room disconnects, participant callbacks still queued are dropped; one already running
// finishes.
func TestNoParticipantCallbacksRunAfterTheRoomDisconnects(t *testing.T) {
	for _, byServer := range []bool{true, false} {
		t.Run(fmt.Sprintf("byServer=%v", byServer), func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			record := func(e string) {
				mu.Lock()
				events = append(events, e)
				mu.Unlock()
			}
			get := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return append([]string(nil), events...)
			}
			release := make(chan struct{})
			room := NewRoom(&RoomCallback{
				OnParticipantConnected: func(rp *RemoteParticipant) { record("connect " + rp.SID()) },
				OnDisconnected:         func() { record("room disconnected") },
				ParticipantCallback: ParticipantCallback{
					OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
						record("published " + pub.SID() + " " + rp.SID())
					},
					OnMetadataChanged: func(_ string, p Participant) {
						record("metadata " + p.SID())
						<-release
					},
				},
			})
			t.Cleanup(room.engine.Close)

			room.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
				Sid: "PB", Identity: "dev-2", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
			}, "m", audioTrack("TR_B", false))})
			require.Eventually(t, func() bool { return len(get()) == 1 }, 5*time.Second, time.Millisecond)
			want := []string{"metadata PB"}
			if byServer {
				room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
				want = append(want, "room disconnected")
			} else {
				room.Disconnect()
			}
			close(release)
			time.Sleep(100 * time.Millisecond)
			require.Equal(t, want, get())
		})
	}
}

// A media track waiting for its participant's callbacks is let go, unreported, when the room
// disconnects.
func TestAMediaTrackWaitingForCallbacksIsLetGoOnDisconnect(t *testing.T) {
	r, _ := newMediaRoom(t)
	release := r.hold("connect")
	t.Cleanup(release)
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
	delivered := deliverMediaTrack(r.Room, "PA", "TR_A")
	time.Sleep(20 * time.Millisecond)
	r.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
	requireClosed(t, delivered, "the media track")
	release()
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, []string{"published TR_A PA", "connect PA"}, r.get())
}

// A media track pion delivers while the participant's callbacks are held up, for a track
// unpublished before they've run, is dropped: the app is told of neither the subscription nor a
// failure.
func TestAMediaTrackUnpublishedWhileWaitingIsDropped(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
	r.requireEvents(t, "published TR_A PA", "connect PA")

	release := r.hold("metadata")
	pa := withMedia(active("PA", 1000), "m1", audioTrack("TR_A", false))
	pa.Version = 1
	r.update(pa)
	delivered := deliverMediaTrack(r.Room, "PA", "TR_A")
	time.Sleep(20 * time.Millisecond)
	pa = withMedia(active("PA", 1000), "m1")
	pa.Version = 2
	r.update(pa)
	release()
	requireClosed(t, delivered, "the media track")
	want := []string{"published TR_A PA", "connect PA", `metadata from "" PA`, "unpublished TR_A PA"}
	r.requireEvents(t, want...)
	time.Sleep(5500 * time.Millisecond) // a subscription waiting for its publication gives up after 5 s
	require.Equal(t, want, r.get())
}

// A media track that arrived before its publication, for a participant that leaves before the
// publication arrives, is dropped: the app isn't told of a failure after the disconnect.
func TestAMediaTrackWaitingForItsPublicationIsDroppedWhenItsParticipantLeaves(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(active("PA", 1000))
	r.requireEvents(t, "connect PA")
	delivered := deliverMediaTrack(r.Room, "PA", "TR_A")
	time.Sleep(20 * time.Millisecond)
	r.update(gone("PA"))
	requireClosed(t, delivered, "the media track")
	want := []string{"connect PA", "disconnect PA"}
	r.requireEvents(t, want...)
	time.Sleep(5500 * time.Millisecond) // a subscription waiting for its publication gives up after 5 s
	require.Equal(t, want, r.get())
}

// A media track that arrives before its publication, for a participant whose callbacks are held
// up, is reported subscribed after the callbacks queued before its publication arrived, its
// publish included.
func TestAMediaTrackThatArrivesBeforeItsPublicationIsReportedSubscribedAfterThePublish(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
	r.requireEvents(t, "published TR_A PA", "connect PA")

	delivered := deliverMediaTrack(r.Room, "PA", "TR_X")
	time.Sleep(20 * time.Millisecond)
	release := r.hold("muted")
	t.Cleanup(release)
	pa := withMedia(active("PA", 1000), "", audioTrack("TR_A", true))
	pa.Version = 1
	r.update(pa)
	pa = withMedia(active("PA", 1000), "", audioTrack("TR_A", true), audioTrack("TR_X", false))
	pa.Version = 2
	r.update(pa)
	time.Sleep(200 * time.Millisecond) // the track sees its publication
	release()
	requireClosed(t, delivered, "the media track")
	r.requireEvents(t, "published TR_A PA", "connect PA", "muted TR_A PA", "published TR_X PA", "subscribed TR_X PA")
}

// A media track whose publication never arrives is reported failed after 5 s, after the
// participant's callbacks queued before then.
func TestAMediaTrackWhosePublicationNeverArrivesIsReportedFailed(t *testing.T) {
	r, _ := newMediaRoom(t)
	r.update(active("PA", 1000))
	r.requireEvents(t, "connect PA")
	start := time.Now()
	delivered := deliverMediaTrack(r.Room, "PA", "TR_X")
	pa := withMedia(active("PA", 1000), "m1")
	pa.Version = 1
	r.update(pa)
	select {
	case <-delivered:
	case <-time.After(publicationWait + 3*time.Second):
		t.Fatal("the media track never finished")
	}
	require.GreaterOrEqual(t, time.Since(start), publicationWait)
	r.requireEvents(t, "connect PA", `metadata from "" PA`, "subscription failed TR_X PA")
}

// A participant callback that waits for a later OnTrackSubscribed about its own participant gets
// it, late, rather than holding up both: the track waits for the participant's callbacks for at
// most subscribedQueueWait.
func TestACallbackWaitingForItsParticipantsSubscribedTrackGetsIt(t *testing.T) {
	for _, where := range []string{"connect", "published"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			subscribed := make(chan struct{}, 1)
			waited := make(chan time.Duration, 1)
			wait := func() {
				start := time.Now()
				select {
				case <-subscribed:
					waited <- time.Since(start)
				case <-time.After(subscribedQueueWait + 3*time.Second):
					waited <- -1
				}
			}
			cb := &RoomCallback{}
			if where == "connect" {
				cb.OnParticipantConnected = func(*RemoteParticipant) { wait() }
			} else {
				cb.ParticipantCallback.OnTrackPublished = func(*RemoteTrackPublication, *RemoteParticipant) { wait() }
			}
			cb.ParticipantCallback.OnTrackSubscribed = func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
				select {
				case subscribed <- struct{}{}:
				default:
				}
			}
			room := NewRoom(cb)
			t.Cleanup(room.engine.Close)
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
				Sid: "PB", Identity: "dev-2", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
			}, "", audioTrack("TR_B", false))})
			delivered := deliverMediaTrack(room, "PB", "TR_B")
			d := <-waited
			t.Logf("the %s callback waited %v", where, d.Round(time.Millisecond))
			require.NotEqual(t, time.Duration(-1), d, "the %s callback never got the subscribe it waited for", where)
			require.Less(t, d, subscribedQueueWait+2*time.Second)
			requireClosed(t, delivered, "the media track")
		})
	}
}

// Once the room disconnects, the rest of the callbacks that report one update are dropped too:
// those after the one running when the room disconnects, for an update that changes several
// things, or for a participant that leaves with a track subscribed.
func TestTheRestOfAnUpdatesCallbacksAreDroppedWhenTheRoomDisconnects(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		r, _ := newMediaRoom(t)
		r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false), audioTrack("TR_B", false)))
		require.Eventually(t, func() bool { return len(r.get()) == 3 }, 5*time.Second, time.Millisecond)
		before := r.get()

		release := r.hold("metadata")
		t.Cleanup(release)
		pa := withMedia(active("PA", 1000), "m1", audioTrack("TR_A", true))
		pa.Version = 1
		r.update(pa)
		time.Sleep(20 * time.Millisecond)
		r.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
		release()
		time.Sleep(100 * time.Millisecond)
		require.Equal(t, append(before, `metadata from "" PA`), r.get())
	})
	t.Run("leave", func(t *testing.T) {
		r, _ := newMediaRoom(t)
		r.update(withMedia(active("PA", 1000), "", audioTrack("TR_A", false)))
		requireClosed(t, deliverMediaTrack(r.Room, "PA", "TR_A"), "the media track")
		require.Eventually(t, func() bool { return len(r.get()) == 3 }, 5*time.Second, time.Millisecond)
		before := r.get()

		release := r.hold("unsubscribed")
		t.Cleanup(release)
		r.update(gone("PA"))
		time.Sleep(20 * time.Millisecond)
		r.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
		release()
		time.Sleep(100 * time.Millisecond)
		require.Equal(t, append(before, "unsubscribed TR_A PA"), r.get())
	})
}

// A new participant's initial tracks are reported published before its connect, as they were
// before callbacks were queued, so a connect callback that waits for them gets them.
func TestAConnectCallbackSeesTheParticipantsInitialTracksPublished(t *testing.T) {
	published := make(chan string, 4)
	got := make(chan []string, 1)
	cb := &RoomCallback{
		OnParticipantConnected: func(*RemoteParticipant) {
			var sids []string
			for len(sids) < 2 {
				select {
				case sid := <-published:
					sids = append(sids, sid)
				case <-time.After(2 * time.Second):
					got <- sids
					return
				}
			}
			got <- sids
		},
	}
	cb.ParticipantCallback.OnTrackPublished = func(pub *RemoteTrackPublication, _ *RemoteParticipant) { published <- pub.SID() }
	room := NewRoom(cb)
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
		Sid: "PB", Identity: "dev-2", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
	}, "", audioTrack("TR_A", false), audioTrack("TR_B", false))})
	select {
	case sids := <-got:
		require.ElementsMatch(t, []string{"TR_A", "TR_B"}, sids, "the connect callback didn't see the initial tracks published")
	case <-time.After(5 * time.Second):
		t.Fatal("the connect callback never ran")
	}
}

// subRoom records each track's subscribed callback as it starts ("subscribed") and returns
// ("subscribed returned"), with its unsubscribed and unpublished callbacks and its participant's
// disconnect, and makes each subscribed callback take as long as subscribedFor says.
type subRoom struct {
	*Room
	mu            sync.Mutex
	events        []string
	subscribedFor func(trackSID string) time.Duration
}

func newSubRoom(t *testing.T, subscribedFor func(string) time.Duration) *subRoom {
	r := &subRoom{subscribedFor: subscribedFor}
	r.Room = NewRoom(&RoomCallback{
		OnParticipantDisconnected: func(rp *RemoteParticipant) { r.add("disconnect " + rp.SID()) },
		ParticipantCallback: ParticipantCallback{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
				r.add("subscribed " + pub.SID())
				time.Sleep(r.subscribedFor(pub.SID()))
				r.add("subscribed returned " + pub.SID())
			},
			OnTrackUnsubscribed: func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
				r.add("unsubscribed " + pub.SID())
			},
			OnTrackUnpublished: func(pub *RemoteTrackPublication, _ *RemoteParticipant) {
				r.add("unpublished " + pub.SID())
			},
			OnMetadataChanged: func(_ string, p Participant) { r.add("metadata " + p.SID()) },
		},
	})
	t.Cleanup(r.engine.Close)
	return r
}

func (r *subRoom) add(e string) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *subRoom) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// A track unpublished while its subscribed callback runs is reported unsubscribed once the
// callback has returned.
func TestATrackUnpublishedWhileItsSubscribedCallbackRunsIsUnsubscribedAfterIt(t *testing.T) {
	r := newSubRoom(t, func(string) time.Duration { return 200 * time.Millisecond })
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
		Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
	}, "", audioTrack("TR_A", false))})
	delivered := deliverMediaTrack(r.Room, "PA", "TR_A")
	require.Eventually(t, func() bool { return len(r.get()) == 1 }, 5*time.Second, time.Millisecond)
	pa := &livekit.ParticipantInfo{Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, Version: 1}
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{pa})
	requireClosed(t, delivered, "the media track")
	want := []string{"subscribed TR_A", "subscribed returned TR_A", "unsubscribed TR_A", "unpublished TR_A"}
	require.Eventually(t, func() bool { return len(r.get()) >= len(want) }, 5*time.Second, time.Millisecond, "events %v", r.get())
	require.Equal(t, want, r.get())
}

// A subscribed callback that keeps running (reading the track, say) holds up its participant's
// later callbacks, from the track's unsubscribe on, for about unsubscribedWait at most.
func TestABlockingSubscribedCallbackHoldsTheQueueForASecondAtMost(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	r := newSubRoom(t, func(string) time.Duration { return 0 })
	r.Room.callback.OnTrackSubscribed = func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
		r.add("subscribed " + pub.SID())
		<-release
	}
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
		Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
	}, "", audioTrack("TR_A", false))})
	_ = deliverMediaTrack(r.Room, "PA", "TR_A")
	require.Eventually(t, func() bool { return len(r.get()) == 1 }, 5*time.Second, time.Millisecond)

	start := time.Now()
	pa := &livekit.ParticipantInfo{Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, Version: 1}
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{pa})
	pa = &livekit.ParticipantInfo{Sid: "PA", Identity: "dev-1", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, Version: 2, Metadata: "m"}
	r.OnParticipantUpdate([]*livekit.ParticipantInfo{pa})
	require.Eventually(t, func() bool { return len(r.get()) == 4 }, unsubscribedWait+3*time.Second, time.Millisecond, "events %v", r.get())
	held := time.Since(start)
	t.Logf("the queue was held %v", held.Round(time.Millisecond))
	require.Equal(t, []string{"subscribed TR_A", "unsubscribed TR_A", "unpublished TR_A", "metadata PA"}, r.get())
	require.GreaterOrEqual(t, held, unsubscribedWait-50*time.Millisecond)
	require.Less(t, held, unsubscribedWait+700*time.Millisecond)
}

// A track subscribed just as it's unpublished, or as its participant leaves, is either reported
// subscribed and then, once the subscribed callback has returned, unsubscribed, or reported
// neither; never unsubscribed first, and never subscribed after its unpublish or disconnect.
func TestASubscribeRacingAnUnpublishOrALeaveIsReportedInOrder(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	var rngMu sync.Mutex
	r := newSubRoom(t, func(string) time.Duration {
		rngMu.Lock()
		defer rngMu.Unlock()
		return time.Duration(rng.Intn(1500)) * time.Microsecond
	})
	const trials = 400
	subscribedCount := 0
	for i := 0; i < trials; i++ {
		sid, identity, tid := fmt.Sprintf("P_%d", i), fmt.Sprintf("id-%d", i), fmt.Sprintf("TR_%d", i)
		r.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
			Sid: sid, Identity: identity, State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
		}, "", audioTrack(tid, false))})
		rngMu.Lock()
		leave := rng.Intn(2) == 0
		mediaAfter := time.Duration(rng.Intn(400)) * time.Microsecond
		removeAfter := time.Duration(rng.Intn(400)) * time.Microsecond
		rngMu.Unlock()
		time.Sleep(time.Millisecond) // the connect and publish have run
		var delivered <-chan struct{}
		deliveredSet := make(chan struct{})
		go func() {
			time.Sleep(mediaAfter)
			delivered = deliverMediaTrack(r.Room, sid, tid)
			close(deliveredSet)
		}()
		time.Sleep(removeAfter)
		removed := "unpublished " + tid
		if leave {
			r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: sid, Identity: identity, State: livekit.ParticipantInfo_DISCONNECTED, JoinedAtMs: 1000}})
			removed = "disconnect " + sid
		} else {
			r.OnParticipantUpdate([]*livekit.ParticipantInfo{{Sid: sid, Identity: identity, State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000, Version: 1}})
		}
		<-deliveredSet
		select {
		case <-delivered:
		case <-time.After(50 * time.Millisecond):
			// it arrived after the unpublish and waits for the publication to come back
		}
		require.Eventually(t, func() bool { return index(r.get(), removed) >= 0 }, 5*time.Second, time.Millisecond)
		time.Sleep(3 * time.Millisecond) // a subscribed callback still running returns
		events := r.get()
		sub, ret, unsub, rem := index(events, "subscribed "+tid), index(events, "subscribed returned "+tid),
			index(events, "unsubscribed "+tid), index(events, removed)
		if sub < 0 {
			require.Negative(t, unsub, "trial %d: unsubscribed without subscribed: %v", i, events)
			continue
		}
		subscribedCount++
		require.True(t, ret >= 0 && unsub > ret && rem > unsub,
			"trial %d (leave %v): want subscribed, subscribed returned, unsubscribed, %s in order, got indexes %d %d %d %d", i, leave, removed, sub, ret, unsub, rem)
	}
	t.Logf("%d of %d tracks were reported subscribed", subscribedCount, trials)
}

func index(events []string, e string) int {
	for i, got := range events {
		if got == e {
			return i
		}
	}
	return -1
}

// Participant callbacks still queued when the server disconnects the room are dropped before the
// room's OnDisconnected runs, not only once it has returned: none runs while it does.
func TestNoParticipantCallbacksRunDuringOnDisconnected(t *testing.T) {
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	release := make(chan struct{})
	room := NewRoom(&RoomCallback{
		OnDisconnected: func() {
			record("room disconnected")
			close(release)
			time.Sleep(200 * time.Millisecond) // the app's own cleanup
			record("room disconnected returns")
		},
		ParticipantCallback: ParticipantCallback{
			OnMetadataChanged: func(_ string, p Participant) {
				record("metadata " + p.SID())
				<-release
			},
			OnTrackPublished: func(pub *RemoteTrackPublication, rp *RemoteParticipant) {
				record("published " + pub.SID() + " " + rp.SID())
			},
		},
	})
	t.Cleanup(room.engine.Close)
	room.OnParticipantUpdate([]*livekit.ParticipantInfo{withMedia(&livekit.ParticipantInfo{
		Sid: "PB", Identity: "dev-2", State: livekit.ParticipantInfo_ACTIVE, JoinedAtMs: 1000,
	}, "m", audioTrack("TR_B", false))})
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 1
	}, 5*time.Second, time.Millisecond)
	room.OnDisconnected(livekit.DisconnectReason_SERVER_SHUTDOWN)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"metadata PB", "room disconnected", "room disconnected returns"}, events)
}
