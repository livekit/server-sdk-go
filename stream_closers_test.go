package lksdk

import (
	"testing"
	"time"

	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
)

func (e *RTCEngine) closerCount() int {
	e.onCloseLock.Lock()
	defer e.onCloseLock.Unlock()
	return len(e.closers)
}

// A stream writer that's closed no longer holds a hook on the engine, so a long-lived room's
// memory doesn't grow with the streams it has sent.
func TestClosedStreamWritersDontAccumulateOnTheEngine(t *testing.T) {
	recv, err := createAgent(t.Name(), NewRoomCallback(), "receiver")
	require.NoError(t, err)
	defer recv.Disconnect()
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()

	for range 100 {
		sender.LocalParticipant.SendText("hello", StreamTextOptions{Topic: "t"})
	}
	w := sender.LocalParticipant.StreamBytes(StreamBytesOptions{Topic: "b"})
	w.Write([]byte("x"), nil)
	w.Close()

	require.Eventually(t, func() bool { return sender.engine.closerCount() == 0 }, 5*time.Second, 50*time.Millisecond,
		"closed stream writers are still registered on the engine: %d", sender.engine.closerCount())
}

// A writer still open when the room disconnects is closed by it.
func TestAnOpenStreamWriterIsClosedWhenTheRoomDisconnects(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	require.Equal(t, 1, sender.engine.closerCount())
	sender.Disconnect()
	require.Eventually(t, w.closed.IsBroken, 5*time.Second, 50*time.Millisecond)
}

// shortenSendWait makes sends on a closed engine give up quickly; each waits the connect timeout.
func shortenSendWait(e *RTCEngine) {
	e.connectionManager.mu.Lock()
	e.connectionManager.incomingRequestParams.connectParams.ConnectTimeout = 500 * time.Millisecond
	e.connectionManager.mu.Unlock()
}

// A writer the engine closes while it's being opened is closed cleanly. Run under -race: the
// engine closes as soon as the writer is registered, on another goroutine.
func TestAStreamWriterOpenedAsTheEngineClosesIsClosed(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	e := sender.engine
	shortenSendWait(e)

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for e.closerCount() == 0 {
			time.Sleep(10 * time.Microsecond)
		}
		e.Close()
	}()
	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	<-closed
	require.Eventually(t, w.closed.IsBroken, 10*time.Second, 20*time.Millisecond)
	require.Zero(t, e.closerCount())
}

// A writer opened after the engine has run its closers is closed rather than registered where
// nothing will close it.
func TestAStreamWriterOpenedAfterTheEngineClosedIsClosed(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	e := sender.engine
	shortenSendWait(e)

	first := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	require.Equal(t, 1, e.closerCount())
	publisher, ok := e.Publisher()
	require.True(t, ok)
	e.Close()
	require.Eventually(t, func() bool {
		e.onCloseLock.Lock()
		defer e.onCloseLock.Unlock()
		return e.closers == nil
	}, 10*time.Second, 10*time.Millisecond, "the engine never ran its closers")
	require.Eventually(t, first.closed.IsBroken, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return publisher.pc.ConnectionState() == webrtc.PeerConnectionStateClosed
	}, 5*time.Second, 10*time.Millisecond)

	started := time.Now()
	text := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	binary := sender.LocalParticipant.StreamBytes(StreamBytesOptions{Topic: "b"})
	require.Less(t, time.Since(started), 500*time.Millisecond)
	require.True(t, text.closed.IsBroken())
	require.True(t, binary.closed.IsBroken())
	require.Nil(t, text.writeQueue)
	require.Nil(t, binary.writeQueue)
	require.Zero(t, e.closerCount())
}
