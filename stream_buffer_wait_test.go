package lksdk

import (
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallDataChannel makes the engine see a data channel whose buffer never drains, as when its
// connection has died but the channel hasn't closed.
func stallDataChannel(e *RTCEngine) {
	e.bufferStatusLow = func(livekit.DataPacket_Kind) bool { return false }
}

func waitFor(t *testing.T, done <-chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(d):
		t.Errorf("%s never returned", what)
	}
}

// A write to a data channel that never drains gives up with an error, and Close then returns,
// rather than both hanging on the writer's lock.
func TestAStreamWriteToAStalledChannelGivesUp(t *testing.T) {
	saved := dataBufferWaitTimeout
	dataBufferWaitTimeout = 500 * time.Millisecond
	defer func() { dataBufferWaitTimeout = saved }()

	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()

	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	stallDataChannel(sender.engine)

	written := make(chan struct{})
	onDone := func() { close(written) }
	w.Write("hello", &onDone)
	waitFor(t, written, 10*time.Second, "Write")
	assert.ErrorIs(t, w.Err(), ErrDataBufferTimeout)

	// A later write cannot fill the gap left by the first write timing out.
	checkedBuffer := make(chan struct{}, 1)
	sender.engine.bufferStatusLow = func(livekit.DataPacket_Kind) bool {
		checkedBuffer <- struct{}{}
		return true
	}
	secondDone := make(chan struct{})
	onSecondDone := func() { close(secondDone) }
	w.Write("later", &onSecondDone)
	waitFor(t, secondDone, 5*time.Second, "second Write")
	assert.Empty(t, checkedBuffer)
	assert.ErrorIs(t, w.Err(), ErrDataBufferTimeout)

	closed := make(chan struct{})
	go func() {
		w.Close()
		close(closed)
	}()
	waitFor(t, closed, 10*time.Second, "Close")
}

// Disconnecting ends a write that's waiting on a data channel that never drains.
func TestDisconnectEndsAStreamWriteWaitingOnAStalledChannel(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)

	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	stallDataChannel(sender.engine)

	written := make(chan struct{})
	onDone := func() { close(written) }
	w.Write("hello", &onDone)
	sender.Disconnect()
	waitFor(t, written, 5*time.Second, "Write")
	assert.ErrorIs(t, w.Err(), ErrAborted)

	closed := make(chan struct{})
	go func() {
		w.Close()
		close(closed)
	}()
	waitFor(t, closed, 10*time.Second, "Close")
}
