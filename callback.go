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
	"github.com/pion/webrtc/v5"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/server-sdk-go/v2/datatrack"
)

// ParticipantAttributesChangedFunc is callback for Participant attribute change event.
// The function is called with an already updated participant state and the map of changes attributes.
// Deleted attributes will have empty string value in the changed map.
type ParticipantAttributesChangedFunc func(changed map[string]string, p Participant)

// ParticipantCallback holds a participant's event handlers.
//
// For a remote participant, OnTrackPublished, OnTrackUnpublished, OnTrackMuted, OnTrackUnmuted,
// OnTrackUnsubscribed, OnTrackSubscriptionFailed, OnMetadataChanged, OnAttributesChanged,
// OnDataTrackPublished and OnDataTrackUnpublished, with the room's OnParticipantConnected and
// OnParticipantDisconnected, are queued: they run off the signal goroutine, in the order of the
// updates they report, after those already reported for the same identity, while different
// identities' run concurrently. A new participant's initial metadata, attributes and tracks are
// reported just before its OnParticipantConnected. That handler runs on its own
// goroutine and may overlap subsequent updates. Avoid changing callback fields concurrently
// with delivery. Initial data track announcements and media subscriptions give
// OnParticipantConnected up to 50 ms for setup, then may overlap it. Initial data track
// announcements deferred during setup can also overlap subsequent participant updates.
// OnParticipantDisconnected waits for connect and those announcements to return,
// as does the next participant under the same identity. Queued callbacks still
// waiting when the room disconnects are dropped.
//
// OnDataTrackPublished can announce the same RemoteTrack with a new SID when
// its publisher rejoins. Existing subscriptions continue to receive frames.
//
// OnTrackSubscribed runs on a goroutine of its own once the callbacks queued before the track
// arrived, or before its publication did if the track came first, have run, so after the track's
// OnTrackPublished, and always after the callbacks about an earlier participant under the same
// identity or SID (a rejoin, a full reconnect). It waits for its own participant's callbacks for at
// most a second: if they're still running then, as when one waits for this OnTrackSubscribed, it
// runs anyway, ahead of them. A track's OnTrackUnsubscribed waits for its OnTrackSubscribed, if
// still running, to return, holding up the identity's queue meanwhile; the unsubscribes of one
// removal (a participant leaving, an update unpublishing tracks) wait at most a second in all. A
// subscribed callback that runs as long as the track does is told it's unsubscribed while it
// runs. A track unpublished before it's subscribed is reported neither subscribed nor
// unsubscribed.
//
// The room applies an update before its callbacks run, so a participant or publication read
// inside a callback shows its current state, which may include later updates still to be
// reported: take what changed from the callback and its arguments.
type ParticipantCallback struct {
	// for local participant
	OnLocalTrackPublished   func(publication *LocalTrackPublication, lp *LocalParticipant)
	OnLocalTrackUnpublished func(publication *LocalTrackPublication, lp *LocalParticipant)

	// for all participants
	OnTrackMuted               func(pub TrackPublication, p Participant)
	OnTrackUnmuted             func(pub TrackPublication, p Participant)
	OnMetadataChanged          func(oldMetadata string, p Participant)
	OnAttributesChanged        ParticipantAttributesChangedFunc
	OnIsSpeakingChanged        func(p Participant)
	OnConnectionQualityChanged func(update *livekit.ConnectionQualityInfo, p Participant)

	// for remote participants
	OnTrackSubscribed                    func(track *webrtc.TrackRemote, publication *RemoteTrackPublication, rp *RemoteParticipant)
	OnTrackUnsubscribed                  func(track *webrtc.TrackRemote, publication *RemoteTrackPublication, rp *RemoteParticipant)
	OnTrackSubscriptionFailed            func(sid string, rp *RemoteParticipant)
	OnTrackSubscriptionPermissionChanged func(publication *RemoteTrackPublication, allowed bool, rp *RemoteParticipant)
	OnTrackPublished                     func(publication *RemoteTrackPublication, rp *RemoteParticipant)
	OnTrackUnpublished                   func(publication *RemoteTrackPublication, rp *RemoteParticipant)
	OnDataTrackPublished                 func(track *datatrack.RemoteTrack, rp *RemoteParticipant)
	OnDataTrackUnpublished               func(track *datatrack.RemoteTrack, rp *RemoteParticipant)
	OnDataReceived                       func(data []byte, params DataReceiveParams) // Deprecated: Use OnDataPacket instead
	OnDataPacket                         func(data DataPacket, params DataReceiveParams)
	OnTranscriptionReceived              func(transcriptionSegments []*TranscriptionSegment, p Participant, publication TrackPublication)
}

// NewParticipantCallback creates a new ParticipantCallback with default no-op handlers.
func NewParticipantCallback() *ParticipantCallback {
	return &ParticipantCallback{
		OnLocalTrackPublished:   func(publication *LocalTrackPublication, lp *LocalParticipant) {},
		OnLocalTrackUnpublished: func(publication *LocalTrackPublication, lp *LocalParticipant) {},

		OnTrackMuted:                         func(pub TrackPublication, p Participant) {},
		OnTrackUnmuted:                       func(pub TrackPublication, p Participant) {},
		OnMetadataChanged:                    func(oldMetadata string, p Participant) {},
		OnAttributesChanged:                  func(changed map[string]string, p Participant) {},
		OnIsSpeakingChanged:                  func(p Participant) {},
		OnConnectionQualityChanged:           func(update *livekit.ConnectionQualityInfo, p Participant) {},
		OnTrackSubscribed:                    func(track *webrtc.TrackRemote, publication *RemoteTrackPublication, rp *RemoteParticipant) {},
		OnTrackUnsubscribed:                  func(track *webrtc.TrackRemote, publication *RemoteTrackPublication, rp *RemoteParticipant) {},
		OnTrackSubscriptionFailed:            func(sid string, rp *RemoteParticipant) {},
		OnTrackSubscriptionPermissionChanged: func(publication *RemoteTrackPublication, allowed bool, rp *RemoteParticipant) {},
		OnTrackPublished:                     func(publication *RemoteTrackPublication, rp *RemoteParticipant) {},
		OnTrackUnpublished:                   func(publication *RemoteTrackPublication, rp *RemoteParticipant) {},
		OnDataTrackPublished:                 func(track *datatrack.RemoteTrack, rp *RemoteParticipant) {},
		OnDataTrackUnpublished:               func(track *datatrack.RemoteTrack, rp *RemoteParticipant) {},
		OnDataReceived:                       func(data []byte, params DataReceiveParams) {},
		OnDataPacket:                         func(data DataPacket, params DataReceiveParams) {},
		OnTranscriptionReceived:              func(transcriptionSegments []*TranscriptionSegment, p Participant, publication TrackPublication) {},
	}
}

// Merge copies non-nil callback functions from other to this callback.
func (cb *ParticipantCallback) Merge(other *ParticipantCallback) {
	if other.OnLocalTrackPublished != nil {
		cb.OnLocalTrackPublished = other.OnLocalTrackPublished
	}
	if other.OnLocalTrackUnpublished != nil {
		cb.OnLocalTrackUnpublished = other.OnLocalTrackUnpublished
	}
	if other.OnTrackMuted != nil {
		cb.OnTrackMuted = other.OnTrackMuted
	}
	if other.OnTrackUnmuted != nil {
		cb.OnTrackUnmuted = other.OnTrackUnmuted
	}
	if other.OnMetadataChanged != nil {
		cb.OnMetadataChanged = other.OnMetadataChanged
	}
	if other.OnAttributesChanged != nil {
		cb.OnAttributesChanged = other.OnAttributesChanged
	}
	if other.OnIsSpeakingChanged != nil {
		cb.OnIsSpeakingChanged = other.OnIsSpeakingChanged
	}
	if other.OnConnectionQualityChanged != nil {
		cb.OnConnectionQualityChanged = other.OnConnectionQualityChanged
	}
	if other.OnTrackSubscribed != nil {
		cb.OnTrackSubscribed = other.OnTrackSubscribed
	}
	if other.OnTrackUnsubscribed != nil {
		cb.OnTrackUnsubscribed = other.OnTrackUnsubscribed
	}
	if other.OnTrackSubscriptionFailed != nil {
		cb.OnTrackSubscriptionFailed = other.OnTrackSubscriptionFailed
	}
	if other.OnTrackSubscriptionPermissionChanged != nil {
		cb.OnTrackSubscriptionPermissionChanged = other.OnTrackSubscriptionPermissionChanged
	}
	if other.OnTrackPublished != nil {
		cb.OnTrackPublished = other.OnTrackPublished
	}
	if other.OnTrackUnpublished != nil {
		cb.OnTrackUnpublished = other.OnTrackUnpublished
	}
	if other.OnDataTrackPublished != nil {
		cb.OnDataTrackPublished = other.OnDataTrackPublished
	}
	if other.OnDataTrackUnpublished != nil {
		cb.OnDataTrackUnpublished = other.OnDataTrackUnpublished
	}
	if other.OnDataReceived != nil {
		cb.OnDataReceived = other.OnDataReceived
	}
	if other.OnDataPacket != nil {
		cb.OnDataPacket = other.OnDataPacket
	}
	if other.OnTranscriptionReceived != nil {
		cb.OnTranscriptionReceived = other.OnTranscriptionReceived
	}
}

type DisconnectionReason string

const (
	LeaveRequested     DisconnectionReason = "leave requested by user"
	UserUnavailable    DisconnectionReason = "remote user unavailable"
	RejectedByUser     DisconnectionReason = "rejected by remote user"
	Failed             DisconnectionReason = "connection to room failed"
	RoomClosed         DisconnectionReason = "room closed"
	ParticipantRemoved DisconnectionReason = "removed by server"
	DuplicateIdentity  DisconnectionReason = "duplicate identity"
	OtherReason        DisconnectionReason = "other reasons"
)

// GetDisconnectionReason converts a protocol disconnect reason to a DisconnectionReason.
// Many protocol reasons (e.g. ROOM_DELETED, SERVER_SHUTDOWN, MEDIA_FAILURE) collapse
// into OtherReason. New code that needs to distinguish between them should read the
// raw protocol value via Room.DisconnectReason() instead.
func GetDisconnectionReason(reason livekit.DisconnectReason) DisconnectionReason {
	// TODO: SDK should forward the original reason and provide helpers like IsRequestedLeave.
	r := OtherReason
	switch reason {
	case livekit.DisconnectReason_CLIENT_INITIATED:
		r = LeaveRequested
	case livekit.DisconnectReason_USER_UNAVAILABLE:
		r = UserUnavailable
	case livekit.DisconnectReason_USER_REJECTED:
		r = RejectedByUser
	case livekit.DisconnectReason_ROOM_CLOSED:
		r = RoomClosed
	case livekit.DisconnectReason_PARTICIPANT_REMOVED:
		r = ParticipantRemoved
	case livekit.DisconnectReason_DUPLICATE_IDENTITY:
		r = DuplicateIdentity
	case livekit.DisconnectReason_JOIN_FAILURE, livekit.DisconnectReason_SIGNAL_CLOSE, livekit.DisconnectReason_STATE_MISMATCH:
		r = Failed
	}
	return r
}

type RoomCallback struct {
	OnDisconnected            func()
	OnDisconnectedWithReason  func(reason DisconnectionReason)
	OnParticipantConnected    func(*RemoteParticipant)
	OnParticipantDisconnected func(*RemoteParticipant)
	OnActiveSpeakersChanged   func([]Participant)
	OnRoomMetadataChanged     func(metadata string)
	OnRecordingStatusChanged  func(isRecording bool)
	OnRoomMoved               func(roomName string, token string)
	OnRoomMovedWithSID        func(roomName string, roomSID string, token string)
	OnReconnecting            func()
	OnReconnected             func()
	OnSignalReconnecting      func()
	OnLocalTrackSubscribed    func(publication *LocalTrackPublication, lp *LocalParticipant)

	// participant events are sent to the room as well
	ParticipantCallback
}

// NewRoomCallback creates a new RoomCallback with default no-op handlers.
func NewRoomCallback() *RoomCallback {
	pc := NewParticipantCallback()
	return &RoomCallback{
		ParticipantCallback: *pc,

		OnDisconnected:            func() {},
		OnDisconnectedWithReason:  func(reason DisconnectionReason) {},
		OnParticipantConnected:    func(participant *RemoteParticipant) {},
		OnParticipantDisconnected: func(participant *RemoteParticipant) {},
		OnActiveSpeakersChanged:   func(participants []Participant) {},
		OnRoomMetadataChanged:     func(metadata string) {},
		OnRecordingStatusChanged:  func(isRecording bool) {},
		OnRoomMoved:               func(roomName string, token string) {},
		OnRoomMovedWithSID:        func(roomName string, roomSID string, token string) {},
		OnReconnecting:            func() {},
		OnReconnected:             func() {},
		OnSignalReconnecting:      func() {},
		OnLocalTrackSubscribed:    func(publication *LocalTrackPublication, lp *LocalParticipant) {},
	}
}

// Merge copies non-nil callback functions from other to this callback.
func (cb *RoomCallback) Merge(other *RoomCallback) {
	if other == nil {
		return
	}

	if other.OnDisconnected != nil {
		cb.OnDisconnected = other.OnDisconnected
	}
	if other.OnDisconnectedWithReason != nil {
		cb.OnDisconnectedWithReason = other.OnDisconnectedWithReason
	}
	if other.OnParticipantConnected != nil {
		cb.OnParticipantConnected = other.OnParticipantConnected
	}
	if other.OnParticipantDisconnected != nil {
		cb.OnParticipantDisconnected = other.OnParticipantDisconnected
	}
	if other.OnActiveSpeakersChanged != nil {
		cb.OnActiveSpeakersChanged = other.OnActiveSpeakersChanged
	}
	if other.OnRoomMetadataChanged != nil {
		cb.OnRoomMetadataChanged = other.OnRoomMetadataChanged
	}
	if other.OnRecordingStatusChanged != nil {
		cb.OnRecordingStatusChanged = other.OnRecordingStatusChanged
	}
	if other.OnRoomMoved != nil {
		cb.OnRoomMoved = other.OnRoomMoved
	}
	if other.OnRoomMovedWithSID != nil {
		cb.OnRoomMovedWithSID = other.OnRoomMovedWithSID
	}
	if other.OnReconnecting != nil {
		cb.OnReconnecting = other.OnReconnecting
	}
	if other.OnReconnected != nil {
		cb.OnReconnected = other.OnReconnected
	}
	if other.OnSignalReconnecting != nil {
		cb.OnSignalReconnecting = other.OnSignalReconnecting
	}
	if other.OnLocalTrackSubscribed != nil {
		cb.OnLocalTrackSubscribed = other.OnLocalTrackSubscribed
	}

	cb.ParticipantCallback.Merge(&other.ParticipantCallback)
}
