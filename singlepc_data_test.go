package lksdk

import (
	"context"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// A participant in single-PC mode that sends right after joining must not lose the send: the
// engine waits for the publisher's data channels to open, as it does in dual-PC mode.
func TestSinglePeerConnectionSendRightAfterJoinIsDelivered(t *testing.T) {
	var got atomic.String
	recv, err := createAgent(t.Name(), NewRoomCallback(), "receiver")
	require.NoError(t, err)
	defer recv.Disconnect()
	require.NoError(t, recv.RegisterTextStreamHandler("t", func(r *TextStreamReader, _ string) {
		got.Store(r.ReadAll())
	}))

	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender", WithSinglePeerConnection())
	require.NoError(t, err)
	defer sender.Disconnect()
	sender.LocalParticipant.SendText("hello", StreamTextOptions{Topic: "t"})

	require.Eventually(t, func() bool { return got.Load() == "hello" }, 5*time.Second, 50*time.Millisecond,
		"a text stream sent right after a single-PC join was dropped")
}

// swapPublisherDataChannel replaces one of the engine's publisher data channels and returns a
// function that puts the original back.
func swapPublisherDataChannel(e *RTCEngine, field **webrtc.DataChannel, dc *webrtc.DataChannel) func() {
	e.dclock.Lock()
	orig := *field
	*field = dc
	e.dclock.Unlock()
	return func() {
		e.dclock.Lock()
		*field = orig
		e.dclock.Unlock()
	}
}

// unopenedDataChannel returns a data channel that stays in Connecting: its peer connection never
// negotiates.
func unopenedDataChannel(t *testing.T, label string) *webrtc.DataChannel {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	dc, err := pc.CreateDataChannel(label, nil)
	require.NoError(t, err)
	require.Equal(t, webrtc.DataChannelStateConnecting, dc.ReadyState())
	return dc
}

// In single-PC mode a connected publisher whose data channel hasn't opened isn't ready to send:
// the wait holds until the channel opens, however the race with the join goes.
func TestSinglePeerConnectionWaitsForAnUnopenedDataChannel(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender", WithSinglePeerConnection())
	require.NoError(t, err)
	defer sender.Disconnect()
	e := sender.engine
	require.Eventually(t, e.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	restore := swapPublisherDataChannel(e, &e.reliableDC, unopenedDataChannel(t, reliableDataChannelName))
	require.True(t, e.IsConnected())
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	err = e.ensurePublisherConnected(ctx, e.dataPacketChannelReady(livekit.DataPacket_RELIABLE))
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded, "ready to send on a reliable channel that hadn't opened")

	restore()
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	require.NoError(t, e.ensurePublisherConnected(ctx, e.dataPacketChannelReady(livekit.DataPacket_RELIABLE)))
}

// A send waits only for its own channel: a reliable send and a data track publication go through
// while the lossy channel is closed.
func TestSinglePeerConnectionReliableSendWithLossyChannelClosed(t *testing.T) {
	var got atomic.String
	recv, err := createAgent(t.Name(), &RoomCallback{ParticipantCallback: ParticipantCallback{
		OnDataPacket: func(data DataPacket, _ DataReceiveParams) {
			if p, ok := data.(*UserDataPacket); ok {
				got.Store(string(p.Payload))
			}
		},
	}}, "receiver")
	require.NoError(t, err)
	defer recv.Disconnect()

	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender", WithSinglePeerConnection(),
		WithConnectTimeout(2*time.Second))
	require.NoError(t, err)
	defer sender.Disconnect()
	e := sender.engine
	require.Eventually(t, e.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	require.NoError(t, e.GetDataChannel(livekit.DataPacket_LOSSY).Close())
	require.Eventually(t, func() bool {
		return e.GetDataChannel(livekit.DataPacket_LOSSY).ReadyState() == webrtc.DataChannelStateClosed
	}, 5*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	require.NoError(t, e.ensurePublisherConnected(ctx, e.dataTrackChannelReady), "data track publication held up by the lossy channel")
	require.NoError(t, sender.LocalParticipant.PublishDataPacket(UserData([]byte("main")), WithDataPublishReliable(true)))
	require.Eventually(t, func() bool { return got.Load() == "main" }, 5*time.Second, 50*time.Millisecond)
}
