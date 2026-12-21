package lksdk

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func completionSender(t *testing.T) *LocalParticipant {
	t.Helper()
	sender, err := createAgent(t.Name(), NewRoomCallback(), "sender", WithSinglePeerConnection())
	require.NoError(t, err)
	t.Cleanup(sender.Disconnect)
	require.Eventually(t, sender.engine.dataPubChannelReady, 10*time.Second, 10*time.Millisecond)
	return sender.LocalParticipant
}

func awaitStreamResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("stream callback did not finish")
		var zero T
		return zero
	}
}

func TestStreamCompletionFrames(t *testing.T) {
	p := completionSender(t)
	// Force Pion to reject an individual frame on an open channel. Change the
	// destination only between sends, after the preceding frame has finished.
	oversized := strings.Repeat("x", 1<<20)

	for _, frame := range []string{"header", "middle chunk", "trailer", "success"} {
		t.Run(frame, func(t *testing.T) {
			dest := []string{"receiver"}
			if frame == "header" {
				dest[0] = oversized
			}
			completed := make(chan error, 2)
			var w *TextStreamWriter
			w = p.StreamText(StreamTextOptions{
				TotalSize:             3 * STREAM_CHUNK_SIZE,
				DestinationIdentities: dest,
				OnProgress: func(float64) {
					if frame == "middle chunk" {
						dest[0] = oversized
					}
				},
				OnComplete: func(err error) {
					w.Close() // safe to reenter
					completed <- err
				},
			})
			if frame == "header" {
				require.ErrorContains(t, w.Err(), "larger than maximum message size")
			} else {
				require.NoError(t, w.Err())
			}
			done := make(chan error, 1)
			onDone := func() { done <- w.Err() }
			w.Write(strings.Repeat("x", 3*STREAM_CHUNK_SIZE), &onDone)
			writeErr := awaitStreamResult(t, done)
			switch frame {
			case "header", "middle chunk":
				require.ErrorContains(t, writeErr, "larger than maximum message size")
				// If a trailer is attempted, it fails differently. The first error must win.
				dest[0] = "\xff" // invalid UTF-8 fails during marshaling
			case "trailer":
				require.NoError(t, writeErr)
				dest[0] = oversized
			default:
				require.NoError(t, writeErr)
			}
			require.Empty(t, completed)
			var closes sync.WaitGroup
			for range 8 {
				closes.Go(w.Close)
			}
			err := awaitStreamResult(t, completed)
			closes.Wait()
			w.Close()
			require.Empty(t, completed)
			require.Equal(t, w.Err(), err)
			if frame == "success" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "larger than maximum message size")
			}
			want := map[string]int{"header": 0, "middle chunk": 1, "trailer": 3, "success": 3}
			require.EqualValues(t, want[frame], w.chunkIndex)
		})
	}
}

func TestStreamCompletionOneShot(t *testing.T) {
	p := completionSender(t)
	file := filepath.Join(t.TempDir(), "test.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0600))
	completed := make(chan error, 2)
	complete := func(err error) { completed <- err }

	p.SendText("hello", StreamTextOptions{Attachments: []string{file}, OnComplete: complete})
	require.NoError(t, awaitStreamResult(t, completed))

	_, err := p.SendFile(file+".missing", StreamBytesOptions{OnComplete: complete})
	require.Error(t, err) // stat failed before a stream was opened
	require.Empty(t, completed)
	_, err = p.SendFile(file+".missing", StreamBytesOptions{TotalSize: 1, OnComplete: complete})
	require.Error(t, err) // read failed after the header
	require.Equal(t, err, awaitStreamResult(t, completed))

	_, err = p.SendFile(file, StreamBytesOptions{OnComplete: complete})
	require.NoError(t, err)
	require.NoError(t, awaitStreamResult(t, completed))

	attrs := map[string]string{"large": strings.Repeat("x", 1<<20)}
	p.SendText("hello", StreamTextOptions{Attributes: attrs, OnComplete: complete})
	require.ErrorContains(t, awaitStreamResult(t, completed), "larger than maximum message size")
	_, err = p.SendFile(file, StreamBytesOptions{Attributes: attrs, OnComplete: complete})
	require.NoError(t, err)
	require.ErrorContains(t, awaitStreamResult(t, completed), "larger than maximum message size")
	require.Empty(t, completed)
}

// Hold the worker in the first onDone so Close must overtake the second write.
func TestStreamCompletionPendingWrite(t *testing.T) {
	p := completionSender(t)
	completed := make(chan error, 2)
	w := p.StreamBytes(StreamBytesOptions{OnComplete: func(err error) { completed <- err }})
	ready, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	first := func() { close(ready); <-release }
	w.Write([]byte("first"), &first)
	awaitStreamResult(t, ready)

	skipped := make(chan struct{})
	second := func() { close(skipped) }
	go w.Write([]byte("second"), &second)
	require.Eventually(t, func() bool {
		w.pendingLock.Lock()
		defer w.pendingLock.Unlock()
		return w.pending == 1
	}, 5*time.Second, time.Millisecond)

	w.Close()
	require.ErrorIs(t, awaitStreamResult(t, completed), ErrWriteNotSent)
	awaitStreamResult(t, skipped)
	require.EqualValues(t, 1, w.chunkIndex)
}

func TestStreamCompletionShutdown(t *testing.T) {
	p := completionSender(t)
	// Keep the peer connected while shutdown runs its callbacks, so the
	// trailer can succeed even though the stream was interrupted.
	closing, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	p.engine.OnClose(func() { close(closing); <-release })
	sent, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	completed := make(chan error, 2)
	w := p.StreamBytes(StreamBytesOptions{
		TotalSize:  1,
		OnProgress: func(float64) { close(sent); <-resume },
		OnComplete: func(err error) { completed <- err },
	})
	w.Write([]byte("x"), nil)
	awaitStreamResult(t, sent)
	go w.Close()
	require.Eventually(t, func() bool {
		w.pendingLock.Lock()
		defer w.pendingLock.Unlock()
		return w.closing
	}, 5*time.Second, time.Millisecond)

	p.engine.Close()
	awaitStreamResult(t, closing)
	unblock()
	require.ErrorIs(t, awaitStreamResult(t, completed), ErrAborted)
	require.ErrorIs(t, w.Err(), ErrAborted)

	// A stream created after the engine took its callbacks must finish too.
	p.SendText("late", StreamTextOptions{OnComplete: func(err error) { completed <- err }})
	require.ErrorIs(t, awaitStreamResult(t, completed), ErrAborted)
}

func TestStreamCompletionAfterTransportsClose(t *testing.T) {
	p := completionSender(t)
	publisher, ok := p.engine.Publisher()
	require.True(t, ok)
	setStreamTestConnectTimeout(p.engine, 500*time.Millisecond)
	p.engine.Close()
	require.Eventually(t, func() bool {
		return publisher.pc.ConnectionState() == webrtc.PeerConnectionStateClosed
	}, 5*time.Second, 10*time.Millisecond)

	textDone, bytesDone := make(chan error, 1), make(chan error, 1)
	started := time.Now()
	text := p.StreamText(StreamTextOptions{OnComplete: func(err error) { textDone <- err }})
	binary := p.StreamBytes(StreamBytesOptions{OnComplete: func(err error) { bytesDone <- err }})
	require.Less(t, time.Since(started), 500*time.Millisecond)
	require.Nil(t, text.writeQueue)
	require.Nil(t, binary.writeQueue)
	require.ErrorIs(t, text.Err(), ErrAborted)
	require.ErrorIs(t, binary.Err(), ErrAborted)
	require.ErrorIs(t, awaitStreamResult(t, textDone), ErrAborted)
	require.ErrorIs(t, awaitStreamResult(t, bytesDone), ErrAborted)
}

func TestStreamCompletionDoesNotBlockShutdown(t *testing.T) {
	p := completionSender(t)
	publisher, ok := p.engine.Publisher()
	require.True(t, ok)

	// Hold both callbacks until the other stream and the transports have
	// closed. Neither callback can run inline on the shutdown goroutine.
	release := make(chan struct{})
	defer close(release)
	textDone, bytesDone := make(chan error, 1), make(chan error, 1)
	p.StreamText(StreamTextOptions{OnComplete: func(err error) {
		textDone <- err
		<-release
	}})
	p.StreamBytes(StreamBytesOptions{OnComplete: func(err error) {
		bytesDone <- err
		<-release
	}})

	p.engine.Close()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, textDone, 1, "text completion")
		assert.Len(c, bytesDone, 1, "byte completion")
		assert.Equal(c, webrtc.PeerConnectionStateClosed, publisher.pc.ConnectionState())
		assert.False(c, p.engine.signalTransport.IsStarted(), "signal transport still running")
	}, 5*time.Second, 10*time.Millisecond)
	require.ErrorIs(t, <-textDone, ErrAborted)
	require.ErrorIs(t, <-bytesDone, ErrAborted)
}

func TestStreamCompletionDoesNotBlockCloseFromProgress(t *testing.T) {
	p := completionSender(t)
	publisher, ok := p.engine.Publisher()
	require.True(t, ok)

	release := make(chan struct{})
	defer close(release)
	pendingClose := make(chan struct{})
	textResult, bytesResult, pendingResult := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	bytes := p.StreamBytes(StreamBytesOptions{OnComplete: func(err error) {
		bytesResult <- err
		select {
		case <-pendingClose:
		case <-release:
		}
	}})
	text := p.StreamText(StreamTextOptions{
		TotalSize:  1,
		OnProgress: func(float64) { bytes.Close() },
		OnComplete: func(err error) { textResult <- err },
	})
	p.StreamText(StreamTextOptions{OnComplete: func(err error) {
		pendingResult <- err
		close(pendingClose)
	}})

	text.Write("x", nil)
	require.NoError(t, awaitStreamResult(t, bytesResult))
	p.engine.Close()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, textResult, 1, "text completion")
		assert.Len(c, pendingResult, 1, "pending completion")
		assert.Equal(c, webrtc.PeerConnectionStateClosed, publisher.pc.ConnectionState())
		assert.False(c, p.engine.signalTransport.IsStarted(), "signal transport still running")
	}, 5*time.Second, 10*time.Millisecond)
	require.ErrorIs(t, <-textResult, ErrAborted)
	require.ErrorIs(t, <-pendingResult, ErrAborted)
}

func TestStreamCompletionAbortedBufferWait(t *testing.T) {
	e := NewRTCEngine(true, nil, nil, nil)
	done := make(chan error, 1)
	go func() { done <- e.waitForBufferStatusLow(livekit.DataPacket_RELIABLE) }()
	e.Close()
	require.ErrorIs(t, awaitStreamResult(t, done), ErrAborted)
}
