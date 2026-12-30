package lksdk

import (
	"io"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
)

func TestStreamReadersReportTrailerResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{name: "complete"},
		{name: "interrupted", reason: streamTrailerInterrupted},
		{name: "other remote error", reason: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room := NewRoom(nil)
			defer room.engine.Close()

			type result struct {
				payload string
				err     error
			}
			text, binary := make(chan result, 1), make(chan result, 1)
			require.NoError(t, room.RegisterTextStreamHandler("text", func(r *TextStreamReader, _ string) {
				data, err := io.ReadAll(r)
				text <- result{payload: string(data), err: err}
			}))
			require.NoError(t, room.RegisterByteStreamHandler("binary", func(r *ByteStreamReader, _ string) {
				binary <- result{payload: string(r.ReadAll()), err: r.Err()}
			}))

			room.OnStreamHeader(&livekit.DataStream_Header{
				StreamId:      "text",
				Topic:         "text",
				ContentHeader: &livekit.DataStream_Header_TextHeader{},
			}, "sender")
			room.OnStreamHeader(&livekit.DataStream_Header{
				StreamId:      "binary",
				Topic:         "binary",
				ContentHeader: &livekit.DataStream_Header_ByteHeader{ByteHeader: &livekit.DataStream_ByteHeader{}},
			}, "sender")

			for _, id := range []string{"text", "binary"} {
				room.OnStreamChunk(&livekit.DataStream_Chunk{StreamId: id, Content: []byte("first chunk")})
				room.OnStreamTrailer(&livekit.DataStream_Trailer{StreamId: id, Reason: tc.reason})
			}

			for _, done := range []<-chan result{text, binary} {
				got := awaitStreamResult(t, done)
				require.Equal(t, "first chunk", got.payload)
				if tc.reason == "" {
					require.NoError(t, got.err)
				} else {
					require.ErrorIs(t, got.err, ErrStreamInterrupted)
					require.ErrorContains(t, got.err, tc.reason)
				}
			}
		})
	}
}

// A stream whose chunks can't be sent reports it through Err, rather than only logging it.
func TestAStreamThatCantBeSentReportsTheError(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()

	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	require.NoError(t, w.Err())

	// The reliable data channel goes away under the writer.
	sender.engine.dclock.RLock()
	dc := sender.engine.reliableDC
	sender.engine.dclock.RUnlock()
	require.NoError(t, dc.Close())

	done := make(chan struct{})
	onDone := func() { close(done) }
	w.Write("hello", &onDone)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the write never finished")
	}
	require.Error(t, w.Err(), "a stream whose chunk wasn't sent reports no error")
}

// A data packet the data channel refuses to send returns the channel's error. The packet is
// larger than the channel's maximum message size, so the send fails on an open channel.
func TestPublishDataPacketReturnsTheSendError(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	require.Eventually(t, sender.engine.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	err = sender.LocalParticipant.PublishDataPacket(UserData(make([]byte, 1<<20)), WithDataPublishReliable(true))
	require.ErrorContains(t, err, "larger than maximum message size", "a send the data channel refused returned no error")
}

// trailerRecorder passes a room's engine events through and records the stream trailers it gets.
type trailerRecorder struct {
	*Room
	trailers chan *livekit.DataStream_Trailer
}

func (r trailerRecorder) OnStreamTrailer(trailer *livekit.DataStream_Trailer) {
	r.trailers <- trailer
	r.Room.OnStreamTrailer(trailer)
}

// A stream that lost a chunk ends with an "interrupted" trailer, so the receiver can tell it from a
// complete stream, and Err keeps the chunk's error rather than the trailer's outcome.
func TestAStreamThatLostAChunkEndsInterrupted(t *testing.T) {
	recv := NewRoom(NewRoomCallback())
	rec := trailerRecorder{Room: recv, trailers: make(chan *livekit.DataStream_Trailer, 4)}
	recv.engine.engineHandler = rec
	require.NoError(t, recv.Join(host, ConnectInfo{
		APIKey: apiKey, APISecret: apiSecret, RoomName: t.Name(), ParticipantIdentity: "receiver",
	}))
	defer recv.Disconnect()

	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	e := sender.engine
	require.Eventually(t, e.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)
	nextTrailer := func() *livekit.DataStream_Trailer {
		select {
		case tr := <-rec.trailers:
			return tr
		case <-time.After(5 * time.Second):
			t.Fatal("no stream trailer arrived")
			return nil
		}
	}
	write := func(w *TextStreamWriter, s string) {
		done := make(chan struct{})
		onDone := func() { close(done) }
		w.Write(s, &onDone)
		<-done
	}

	// A complete stream ends with the empty reason.
	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	write(w, "whole")
	w.Close()
	require.NoError(t, w.Err())
	require.Equal(t, "", nextTrailer().Reason)

	// A chunk can't be sent while the reliable channel is a closed one; the trailer is sent after
	// the real channel is back.
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()
	closedDC, err := pc.CreateDataChannel(reliableDataChannelName, nil)
	require.NoError(t, err)
	require.NoError(t, closedDC.Close())

	w = sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	write(w, "first")
	setStreamTestConnectTimeout(e, 500*time.Millisecond)
	e.dclock.Lock()
	reliable := e.reliableDC
	e.reliableDC = closedDC
	e.dclock.Unlock()
	write(w, "second")
	chunkErr := w.Err()
	require.Error(t, chunkErr, "the chunk sent on a closed channel reported no error")
	e.dclock.Lock()
	e.reliableDC = reliable
	e.dclock.Unlock()
	setStreamTestConnectTimeout(e, 10*time.Second)
	require.Eventually(t, func() bool {
		pub, ok := e.Publisher()
		return ok && pub.IsConnected() && e.dataPubChannelReady()
	}, 10*time.Second, 10*time.Millisecond)

	w.Close()
	require.Equal(t, streamTrailerInterrupted, nextTrailer().Reason)
	require.Equal(t, chunkErr, w.Err())
}

// setStreamTestConnectTimeout changes how long a send waits for the publisher, after the join.
func setStreamTestConnectTimeout(e *RTCEngine, d time.Duration) {
	cm := e.connectionManager
	cm.mu.Lock()
	cm.incomingRequestParams.connectParams.ConnectTimeout = d
	cm.mu.Unlock()
}
