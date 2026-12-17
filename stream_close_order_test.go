package lksdk

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// A Close called once Write has returned sends the trailer after that write's data, so nothing a
// Write accepted is dropped. With one P the writer's worker doesn't run between Write's hand-off
// and Close unless Close waits for it.
func TestStreamCloseAfterWriteKeepsTheWrite(t *testing.T) {
	var got atomic.String
	recv, err := createAgent(t.Name(), NewRoomCallback(), "receiver")
	require.NoError(t, err)
	defer recv.Disconnect()
	require.NoError(t, recv.RegisterTextStreamHandler("t", func(r *TextStreamReader, _ string) {
		got.Store(r.ReadAll())
	}))

	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	require.Eventually(t, sender.engine.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	first := make(chan struct{})
	onFirst := func() { close(first) }
	w.Write("first", &onFirst)
	<-first

	procs := runtime.GOMAXPROCS(1)
	w.Write("second", nil)
	w.Close()
	runtime.GOMAXPROCS(procs)

	require.NoError(t, w.Err())
	require.Eventually(t, func() bool { return got.Load() != "" }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "firstsecond", got.Load())
	require.EqualValues(t, len("firstsecond"), w.bytesWritten)
}

// Write returns only once the writer's worker holds the writer's lock for the data, so a Close
// that follows can't take the lock first.
func TestStreamWriteReturnsOnceTheWriteHasStarted(t *testing.T) {
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	require.Eventually(t, sender.engine.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	w := sender.LocalParticipant.StreamText(StreamTextOptions{Topic: "t"})
	defer w.Close()
	w.lock.Lock()
	returned := make(chan struct{})
	go func() {
		w.Write("data", nil)
		close(returned)
	}()
	select {
	case <-returned:
		w.lock.Unlock()
		t.Fatal("Write returned before the writer started on the data")
	case <-time.After(200 * time.Millisecond):
	}
	w.lock.Unlock()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Write never returned")
	}
}

// SendText closes its writer from the write's onDone, on the writer's worker; that must not wait on
// itself.
func TestSendTextClosesTheStream(t *testing.T) {
	var got atomic.String
	recv, err := createAgent(t.Name(), NewRoomCallback(), "receiver")
	require.NoError(t, err)
	defer recv.Disconnect()
	require.NoError(t, recv.RegisterTextStreamHandler("t", func(r *TextStreamReader, _ string) {
		got.Store(r.ReadAll())
	}))
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender")
	require.NoError(t, err)
	defer sender.Disconnect()
	require.Eventually(t, sender.engine.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)

	sender.LocalParticipant.SendText("hello", StreamTextOptions{Topic: "t"})
	require.Eventually(t, func() bool { return got.Load() == "hello" }, 5*time.Second, 20*time.Millisecond)
}
