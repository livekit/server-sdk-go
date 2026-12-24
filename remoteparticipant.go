// Copyright 2023 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package lksdk

import (
	"sync"
	"time"

	"github.com/pion/webrtc/v5"

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"
)

type RemoteParticipant struct {
	baseParticipant
	pliWriter PLIWriter
	engine    *RTCEngine
	room      *Room

	// subMu makes applying a subscribed track and removing its publication happen one after the
	// other. It guards subscribing, which holds, for each publication whose OnTrackSubscribed
	// callbacks are running, a channel closed once they've returned.
	subMu       sync.Mutex
	subscribing map[*RemoteTrackPublication]chan struct{}

	// started is closed once the identity's queue reaches this participant object: callbacks
	// queued before it, about an earlier object under the same identity or SID (a rejoin, a full
	// reconnect), have run.
	started   chan struct{}
	startOnce sync.Once

	// Set before markStarted for participants with a connect callback.
	connectDone       chan struct{} // handler returned
	tracksReady       chan struct{} // handler returned or setup time elapsed
	initialDataTracks map[livekit.TrackID]bool
	pendingData       []func()      // guarded by room.eventsLock until tracksReady closes
	initialDataDone   chan struct{} // deferred callbacks returned

	// unpublished holds when each recently removed publication was removed, for a track that
	// arrived before its publication and waits for it (Room.waitPublication). Guarded by subMu.
	unpublished map[string]time.Time
}

// wasUnpublished reports whether the publication sid was removed while a track might still be
// waiting for it.
func (p *RemoteParticipant) wasUnpublished(sid string) bool {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	_, ok := p.unpublished[sid]
	return ok
}

// markStarted closes started, once.
func (p *RemoteParticipant) markStarted() {
	p.startOnce.Do(func() { close(p.started) })
}

// unsubscribedWait bounds how long one removal's OnTrackUnsubscribed callbacks, on the
// participant's queue, wait in all for their OnTrackSubscribed callbacks, still running, to
// return (unsubscribedDeadline). A subscribed callback can run as long
// as the track does (reading it, say), and the queue is held while it waits.
const unsubscribedWait = time.Second

// newRemoteParticipant returns the participant and the callbacks that report its initial
// metadata, attributes and tracks, for the caller to run.
func newRemoteParticipant(pi *livekit.ParticipantInfo, room *Room, pliWriter PLIWriter, log protoLogger.Logger) (*RemoteParticipant, []func()) {
	p := &RemoteParticipant{
		baseParticipant: *newBaseParticipant(room.callback, log.WithValues("isLocal", false)),
		engine:          room.engine,
		room:            room,
		pliWriter:       pliWriter,
		started:         make(chan struct{}),
	}
	return p, p.updateInfoEvents(pi)
}

func (p *RemoteParticipant) updateInfo(pi *livekit.ParticipantInfo) {
	runEvents(p.updateInfoEvents(pi))
}

// updateInfoEvents applies pi, including its tracks, and returns the callbacks that report the
// change, in order, for the caller to run.
func (p *RemoteParticipant) updateInfoEvents(pi *livekit.ParticipantInfo) []func() {
	ok, events := p.baseParticipant.updateInfoEvents(pi, p)
	if !ok {
		// not a valid update, could be due to older version
		return nil
	}
	// update tracks
	validPubs := make(map[string]TrackPublication)
	newPubs := make(map[string]TrackPublication)

	for _, ti := range pi.Tracks {
		pub := p.getPublication(ti.Sid)
		if pub == nil {
			// new track
			remotePub := &RemoteTrackPublication{}
			remotePub.updateInfo(ti)
			remotePub.engine = p.engine
			remotePub.participantID = p.sid
			p.addPublication(remotePub)
			newPubs[ti.Sid] = remotePub
			pub = remotePub
		} else {
			wasMuted := pub.IsMuted()
			pub.updateInfo(ti)
			if muted := ti.Muted; muted != wasMuted {
				events = append(events, func() {
					if muted {
						p.Callback.OnTrackMuted(pub, p)
						p.roomCallback.OnTrackMuted(pub, p)
					} else {
						p.Callback.OnTrackUnmuted(pub, p)
						p.roomCallback.OnTrackUnmuted(pub, p)
					}
				})
			}
		}
		validPubs[ti.Sid] = pub
	}

	// send events for new publications
	for _, pub := range newPubs {
		events = append(events, func() {
			p.Callback.OnTrackPublished(pub.(*RemoteTrackPublication), p)
			p.roomCallback.OnTrackPublished(pub.(*RemoteTrackPublication), p)
		})
	}

	var toUnpublish []string
	p.tracks.Range(func(key, value interface{}) bool {
		sid := key.(string)
		if validPubs[sid] == nil {
			toUnpublish = append(toUnpublish, sid)
		}
		return true
	})
	wait := &unsubscribedDeadline{}
	for _, sid := range toUnpublish {
		events = append(events, p.removePublication(sid, true, wait)...)
	}
	return events
}

func (p *RemoteParticipant) addSubscribedMediaTrack(
	track *webrtc.TrackRemote,
	trackSID string,
	receiver *webrtc.RTPReceiver,
) {
	p.subMu.Lock()
	pub := p.getPublication(trackSID)
	if pub == nil || p.room.closed() {
		// The publication may have gone away or the room disconnected while we waited for subMu.
		p.subMu.Unlock()
		return
	}
	pub.setReceiverAndTrack(receiver, track)
	done := make(chan struct{})
	if p.subscribing == nil {
		p.subscribing = make(map[*RemoteTrackPublication]chan struct{})
	}
	p.subscribing[pub] = done
	p.subMu.Unlock()
	defer func() {
		p.subMu.Lock()
		if p.subscribing[pub] == done {
			delete(p.subscribing, pub)
		}
		p.subMu.Unlock()
		close(done)
	}()

	p.engine.log.Infow(
		"track subscribed",
		"participant", p.Identity(),
		"trackID", pub.sid.Load(),
		"kind", pub.kind.Load(),
	)
	// Logging and the participant handler can both block. Check again at
	// each dispatch so disconnect can drop the remaining callbacks without
	// waiting for a handler that's already running.
	if p.room.closed() {
		return
	}
	p.Callback.OnTrackSubscribed(track, pub, p)
	if !p.room.closed() {
		p.roomCallback.OnTrackSubscribed(track, pub, p)
	}
}

func (p *RemoteParticipant) getPublication(trackSID string) *RemoteTrackPublication {
	if pub, ok := p.baseParticipant.getPublication(trackSID).(*RemoteTrackPublication); ok {
		return pub
	}
	return nil
}

// removePublication removes the track and returns the callbacks that report it, for the caller to
// run. Its unsubscribe's wait for the subscribed callback shares wait with the update's other
// removals.
func (p *RemoteParticipant) removePublication(sid string, sendUnpublish bool, wait *unsubscribedDeadline) []func() {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	pub := p.getPublication(sid)
	if pub == nil {
		p.engine.log.Warnw("could not find track to unpublish", nil, "sid", sid)
		return nil
	}

	switch pub.Kind() {
	case TrackKindAudio:
		p.audioTracks.Delete(sid)
	case TrackKindVideo:
		p.videoTracks.Delete(sid)
	}
	p.tracks.Delete(sid)
	now := time.Now()
	for old, at := range p.unpublished {
		if now.Sub(at) > publicationWait {
			delete(p.unpublished, old)
		}
	}
	if p.unpublished == nil {
		p.unpublished = make(map[string]time.Time)
	}
	p.unpublished[sid] = now

	var events []func()
	if track := pub.TrackRemote(); track != nil {
		events = append(events, p.unsubscribeEvent(track, pub, wait))
	}
	if sendUnpublish {
		events = append(events, func() {
			p.Callback.OnTrackUnpublished(pub, p)
			p.roomCallback.OnTrackUnpublished(pub, p)
		})
	}
	return events
}

func (p *RemoteParticipant) WritePLI(ssrc webrtc.SSRC) {
	p.pliWriter(ssrc)
}

// unpublishAllTracks removes the participant's tracks and returns the callbacks that report the
// subscribed ones unsubscribed, for the caller to run.
func (p *RemoteParticipant) unpublishAllTracks() []func() {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	var events []func()
	wait := &unsubscribedDeadline{}
	p.tracks.Range(func(_, value interface{}) bool {
		pub := value.(*RemoteTrackPublication)
		if track := pub.TrackRemote(); track != nil {
			events = append(events, p.unsubscribeEvent(track, pub, wait))
		}
		return true
	})
	p.tracks.Clear()
	p.audioTracks.Clear()
	p.videoTracks.Clear()
	return events
}

// Capture the in-flight subscription under subMu. A disconnect while
// waiting or inside the participant handler cancels the remaining dispatch.
func (p *RemoteParticipant) unsubscribeEvent(track *webrtc.TrackRemote, pub *RemoteTrackPublication, wait *unsubscribedDeadline) func() {
	subscribing := p.subscribing[pub]
	return func() {
		p.waitSubscribed(subscribing, pub.SID(), wait)
		if p.room.closed() {
			return
		}
		p.Callback.OnTrackUnsubscribed(track, pub, p)
		if !p.room.closed() {
			p.roomCallback.OnTrackUnsubscribed(track, pub, p)
		}
	}
}

// unsubscribedDeadline is one removal's bound on its unsubscribes' waits: a participant leaving,
// or an update unpublishing tracks, holds the queue for at most unsubscribedWait in all, however
// many tracks it removes. The deadline starts with the first wait.
type unsubscribedDeadline struct {
	mu       sync.Mutex
	deadline time.Time
}

// left returns how much of the bound is left, starting it if this is the first wait.
func (d *unsubscribedDeadline) left() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadline.IsZero() {
		d.deadline = time.Now().Add(unsubscribedWait)
	}
	return max(time.Until(d.deadline), 0)
}

// waitSubscribed waits, within the removal's bound, for a track's OnTrackSubscribed callbacks to
// return, given the channel subscribing held for it, if any, when its publication was removed.
func (p *RemoteParticipant) waitSubscribed(subscribing <-chan struct{}, trackSID string, wait *unsubscribedDeadline) {
	if subscribing == nil {
		return
	}
	start := time.Now()
	timer := time.NewTimer(wait.left())
	defer timer.Stop()
	select {
	case <-subscribing:
	case <-p.room.eventsDone:
	case <-timer.C:
		p.engine.log.Warnw(
			"track subscribed callback still running, reporting it unsubscribed", nil,
			"participant", p.Identity(),
			"trackID", trackSID,
			"waited", time.Since(start),
		)
	}
}

func (p *RemoteParticipant) SetLogger(logger protoLogger.Logger) {
	p.baseParticipant.SetLogger(logger.WithValues("isLocal", false))
}
