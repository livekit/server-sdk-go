package lksdk

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v5"

	"github.com/livekit/server-sdk-go/v2/datatrack"
)

// In a synctest bubble, open must return before the clock has to
// advance, even if a handler is still blocked.
func openGateWithoutWaiting(t *testing.T, g *callbackGate) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		g.open()
		close(returned)
	}()
	synctest.Wait()
	select {
	case <-returned:
	default:
		t.Fatal("open waited on a callback")
	}
}

// The first callback uses half the budget. None of the eight track readers
// behind it returns until the test releases them. Both the readers and a live
// disconnect must run within the original budget, even in combination.
func TestCallbackGateSharesOneReplayBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{}
		first, release := make(chan struct{}), make(chan struct{})
		finishFirst := sync.OnceFunc(func() { close(first) })
		defer finishFirst()
		defer close(release)
		const readers = 8
		started := make(chan *RemoteTrackPublication, readers)
		disconnected := make(chan struct{})
		cb := NewRoomCallback()
		cb.OnReconnecting = func() { <-first }
		cb.OnTrackSubscribed = func(_ *webrtc.TrackRemote, pub *RemoteTrackPublication, _ *RemoteParticipant) {
			started <- pub
			<-release
		}
		cb.OnDisconnected = func() { close(disconnected) }
		w := g.wrap(cb)
		w.OnReconnecting()
		want := make(map[*RemoteTrackPublication]bool)
		for range readers {
			pub := &RemoteTrackPublication{}
			want[pub] = true
			w.OnTrackSubscribed(nil, pub, nil)
		}

		start := time.Now()
		openGateWithoutWaiting(t, g)
		if len(started) != 0 {
			t.Fatal("replay skipped the first handler before its budget elapsed")
		}
		w.OnDisconnected()
		time.AfterFunc(replayPatience/2, finishFirst)
		select {
		case <-disconnected:
		case <-time.After(time.Second):
			t.Fatalf("live disconnect still waiting after 1s (%d of %d readers started)", len(started), readers)
		}
		synctest.Wait()
		if elapsed := time.Since(start); elapsed > replayPatience {
			t.Fatalf("disconnect waited %v, budget %v", elapsed, replayPatience)
		}
		for len(started) != 0 {
			delete(want, <-started)
		}
		if len(want) != 0 {
			t.Fatalf("%d readers still waiting after the replay budget", len(want))
		}
	})
}

// An unpublish can already be queued, arrive during replay, or arrive after
// independent calls have resumed. None may overtake its own publication.
func TestCallbackGateOrdersTrackLifecycle(t *testing.T) {
	for _, when := range []string{"held", "replaying", "open"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &callbackGate{}
				slow, other := &RemoteTrackPublication{}, &RemoteTrackPublication{}
				rp := &RemoteParticipant{}
				release := make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				started, progress := make(chan struct{}), make(chan struct{})
				var published atomic.Bool
				unpublished := make(chan bool, 1)
				cb := NewRoomCallback()
				cb.OnTrackPublished = func(pub *RemoteTrackPublication, _ *RemoteParticipant) {
					if pub == slow {
						close(started)
						<-release
						published.Store(true)
					} else {
						close(progress)
					}
				}
				cb.OnTrackUnpublished = func(*RemoteTrackPublication, *RemoteParticipant) {
					unpublished <- published.Load()
				}
				w := g.wrap(cb)
				w.OnTrackPublished(slow, rp)
				if when == "held" {
					w.OnTrackUnpublished(slow, rp)
				}
				openGateWithoutWaiting(t, g)
				select {
				case <-started:
				default:
					t.Fatal("held publication didn't start")
				}
				if when == "replaying" {
					w.OnTrackUnpublished(slow, rp)
				}
				w.OnTrackPublished(other, rp)
				select {
				case <-progress:
				case <-time.After(time.Second):
					t.Fatal("another track of the same participant was blocked")
				}
				synctest.Wait()
				if when == "open" {
					w.OnTrackUnpublished(slow, rp)
					synctest.Wait()
				}
				if len(unpublished) != 0 {
					t.Fatal("unpublish overtook a running publish")
				}
				// Keep the publish running for two more virtual replay budgets.
				// Only its completion may unblock this track's unpublish.
				time.AfterFunc(2*replayPatience, finish)
				select {
				case ok := <-unpublished:
					if !ok {
						t.Fatal("unpublish ran before publish finished")
					}
				case <-time.After(time.Second):
					t.Fatal("unpublish lost after publish finished")
				}
			})
		})
	}
}

// Also exercise objects that haven't started at expiry. The release must
// register their order before dispatching the backlog or admitting live calls.
func TestCallbackGateOrdersLifecyclesReleasedTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{}
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		started, ended := make(chan struct{}, 3), make(chan struct{}, 3)
		block := func() { started <- struct{}{}; <-release }
		done := func() { ended <- struct{}{} }
		cb := NewRoomCallback()
		cb.OnReconnecting = func() { <-release }
		cb.OnLocalTrackPublished = func(*LocalTrackPublication, *LocalParticipant) { block() }
		cb.OnLocalTrackUnpublished = func(*LocalTrackPublication, *LocalParticipant) { done() }
		cb.OnDataTrackPublished = func(*datatrack.RemoteTrack, *RemoteParticipant) { block() }
		cb.OnDataTrackUnpublished = func(*datatrack.RemoteTrack, *RemoteParticipant) { done() }
		cb.OnParticipantConnected = func(*RemoteParticipant) { block() }
		cb.OnParticipantDisconnected = func(*RemoteParticipant) { done() }
		w := g.wrap(cb)
		local, data, rp := &LocalTrackPublication{}, &datatrack.RemoteTrack{}, &RemoteParticipant{}
		w.OnReconnecting()
		w.OnLocalTrackPublished(local, nil)
		w.OnDataTrackPublished(data, rp)
		w.OnParticipantConnected(rp)
		w.OnLocalTrackUnpublished(local, nil)
		w.OnDataTrackUnpublished(data, rp)
		start := time.Now()
		openGateWithoutWaiting(t, g)
		deadline := time.After(time.Second)
		for range 3 {
			select {
			case <-started:
			case <-deadline:
				t.Fatal("independent lifecycles did not start")
			}
		}
		if elapsed := time.Since(start); elapsed > replayPatience {
			t.Fatalf("independent lifecycles started after %v, budget %v", elapsed, replayPatience)
		}
		w.OnParticipantDisconnected(rp)
		synctest.Wait()
		if len(ended) != 0 {
			t.Fatal("a lifecycle ended before its first handler returned")
		}
		finish()
		synctest.Wait()
		if len(ended) != 3 {
			t.Fatalf("only %d of 3 lifecycles completed", len(ended))
		}
	})
}

// If the data handler itself outlasts replay, both held and live data
// callbacks must queue behind it, while unrelated calls can proceed.
func TestCallbackGateOrdersDataAcrossReplayTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{}
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		calls := make(chan string, 5)
		cb := NewRoomCallback()
		cb.OnDataReceived = func(data []byte, _ DataReceiveParams) {
			calls <- string(data)
			<-release
		}
		cb.OnDataPacket = func(data DataPacket, _ DataReceiveParams) {
			calls <- string(data.(*UserDataPacket).Payload)
		}
		cb.OnTranscriptionReceived = func([]*TranscriptionSegment, Participant, TrackPublication) {
			calls <- "transcription"
		}
		cb.OnDisconnected = func() { calls <- "disconnect" }
		w := g.wrap(cb)
		w.OnDataReceived([]byte("legacy"), DataReceiveParams{})
		w.OnDataPacket(&UserDataPacket{Payload: []byte("held")}, DataReceiveParams{})
		openGateWithoutWaiting(t, g)
		w.OnTranscriptionReceived(nil, nil, nil)
		time.Sleep(2 * replayPatience)
		synctest.Wait()
		w.OnDataPacket(&UserDataPacket{Payload: []byte("live")}, DataReceiveParams{})
		w.OnDisconnected()
		synctest.Wait()
		if len(calls) != 2 || <-calls != "legacy" || <-calls != "disconnect" {
			t.Fatal("data overtook a running handler or blocked disconnect")
		}
		finish()
		synctest.Wait()
		if len(calls) != 3 || <-calls != "held" || <-calls != "transcription" || <-calls != "live" {
			t.Fatal("data delivered out of order")
		}
		if len(g.running) != 0 {
			t.Fatal("drained data queue retained")
		}
	})
}
