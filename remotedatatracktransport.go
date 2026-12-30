// Copyright 2026 LiveKit, Inc.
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

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/server-sdk-go/v2/datatrack"
)

// remoteDataTrackTransport connects the remote data track manager to the engine and the room's
// callbacks.
type remoteDataTrackTransport struct {
	room *Room
	// publishers maps each published track to its publisher, which a disconnect removes from the
	// room before the track is unpublished
	publishers sync.Map // *datatrack.RemoteTrack -> *RemoteParticipant
}

func (t *remoteDataTrackTransport) SendUpdateSubscription(req *livekit.UpdateDataSubscription) error {
	return t.room.engine.SendUpdateDataSubscription(req)
}

// The data track callbacks run in order with the publisher identity's participant callbacks, after
// the connect for the participant that published the track, so they're off the signal goroutine.

// OnTrackPublished reports a newly published track.
func (t *remoteDataTrackTransport) OnTrackPublished(track *datatrack.RemoteTrack) {
	rp := t.room.GetParticipantByIdentity(track.PublisherIdentity())
	if rp != nil {
		t.publishers.Store(track, rp)
	}
	t.room.queueDataTrackEvent(track.PublisherIdentity(), track.Info().SID, rp, func() {
		if rp != nil {
			rp.Callback.OnDataTrackPublished(track, rp)
		}
		t.room.callback.OnDataTrackPublished(track, rp)
	})
}

// OnTrackUnpublished reports the track against the participant that published it, which after a
// rejoin under the same identity isn't the identity's current participant. That participant is
// looked up by SID, so after a full reconnect, which re-adds each participant as a new object under
// the same SID, it's the current object.
func (t *remoteDataTrackTransport) OnTrackUnpublished(track *datatrack.RemoteTrack) {
	var rp *RemoteParticipant
	if publisher, ok := t.publishers.LoadAndDelete(track); ok {
		rp = publisher.(*RemoteParticipant)
		if current := t.room.GetParticipantBySID(rp.SID()); current != nil {
			rp = current
		}
	} else {
		rp = t.room.GetParticipantByIdentity(track.PublisherIdentity())
	}
	t.room.queueDataTrackEvent(track.PublisherIdentity(), track.Info().SID, rp, func() {
		if rp != nil {
			rp.Callback.OnDataTrackUnpublished(track, rp)
		}
		t.room.callback.OnDataTrackUnpublished(track, rp)
	})
}

// OnTrackReassigned reports a track carried over to a new participant, after its publisher rejoined
// under the same identity, as published by that participant. The track is the same RemoteTrack and
// keeps its subscriptions. A reassignment within one participant reports nothing.
func (t *remoteDataTrackTransport) OnTrackReassigned(track *datatrack.RemoteTrack) {
	rp := t.room.GetParticipantByIdentity(track.PublisherIdentity())
	if rp == nil {
		return
	}
	if previous, ok := t.publishers.Swap(track, rp); ok && previous.(*RemoteParticipant) == rp {
		return
	}
	t.room.queueDataTrackEvent(track.PublisherIdentity(), track.Info().SID, rp, func() {
		rp.Callback.OnDataTrackPublished(track, rp)
		t.room.callback.OnDataTrackPublished(track, rp)
	})
}
