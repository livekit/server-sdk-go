package lksdk

import (
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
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
