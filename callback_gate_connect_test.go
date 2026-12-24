package lksdk

import (
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// Negotiate only the subscriber connection, using the in-process peer's
// gathered host candidates. No LiveKit server or external ICE service is needed.
func successfulCallbackJoin(t *testing.T, sendUpdate <-chan struct{}) string {
	t.Helper()
	var settings webrtc.SettingEngine
	settings.SetLite(true)
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	_, err = pc.CreateDataChannel(reliableDataChannelName, nil)
	require.NoError(t, err)
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	select {
	case <-gathered:
	case <-time.After(time.Second):
		t.Fatal("local peer did not gather candidates")
	}

	return silentAfterJoin(t, func(c *websocket.Conn) {
		writeSignalResponse(c, &livekit.SignalResponse{Message: &livekit.SignalResponse_Offer{
			Offer: &livekit.SessionDescription{Type: "offer", Sdp: pc.LocalDescription().SDP},
		}})
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req livekit.SignalRequest
			if err := proto.Unmarshal(data, &req); err != nil {
				t.Errorf("decoding subscriber answer: %v", err)
				return
			}
			if answer := req.GetAnswer(); answer != nil {
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.Sdp}); err != nil {
					t.Errorf("setting subscriber answer: %v", err)
					return
				}
				select {
				case <-sendUpdate:
					writeSignalResponse(c, &livekit.SignalResponse{Message: &livekit.SignalResponse_Update{Update: &livekit.ParticipantUpdate{
						Participants: []*livekit.ParticipantInfo{{Sid: "PA_later", Identity: "later", State: livekit.ParticipantInfo_ACTIVE}},
					}}})
				case <-t.Context().Done():
				}
				return
			}
		}
	})
}

// OnRoomJoined publishes the snapshot's track before signaling starts. A
// handler that blocks there proves that Connect returns independently and
// that a later room event can still make progress, through either entry point.
func TestSuccessfulConnectReplaysJoinAndAcceptsLiveCallbacks(t *testing.T) {
	for how, connect := range callbackConnectors() {
		t.Run(how, func(t *testing.T) {
			sendUpdate := make(chan struct{})
			url := successfulCallbackJoin(t, sendUpdate)
			release := make(chan struct{})
			defer close(release)
			held, live := make(chan string, 1), make(chan string, 1)
			cb := NewRoomCallback()
			cb.OnTrackPublished = func(pub *RemoteTrackPublication, _ *RemoteParticipant) {
				held <- pub.SID()
				<-release
			}
			cb.OnParticipantConnected = func(rp *RemoteParticipant) { live <- rp.Identity() }
			type result struct {
				room *Room
				err  error
			}
			joined := make(chan result)
			go func() {
				room, err := connect(url, cb)
				select {
				case joined <- result{room, err}:
				case <-release:
					if room != nil {
						room.Disconnect()
					}
				}
			}()

			select {
			case r := <-joined:
				require.NoError(t, r.err)
				require.NotNil(t, r.room)
				defer r.room.Disconnect()
			case <-time.After(2 * time.Second):
				t.Fatal("connect did not return while the join handler was blocked")
			}
			deadline := time.After(time.Second)
			select {
			case sid := <-held:
				require.Equal(t, "TR_existing", sid)
			case <-deadline:
				t.Fatal("successful connect did not replay the initial publication")
			}
			close(sendUpdate)
			select {
			case identity := <-live:
				require.Equal(t, "later", identity)
			case <-deadline:
				t.Fatal("live participant callback stuck behind the initial publication")
			}
		})
	}
}
