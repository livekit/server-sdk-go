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

package datatrack

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	dtp "github.com/livekit/protocol/datatrack"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/stretchr/testify/require"
)

// fakeRemoteTransport records what the manager sends and emits, in order.
type fakeRemoteTransport struct {
	subscriptionUpdates chan *livekit.UpdateDataSubscription
	published           chan *RemoteTrack
	unpublished         chan *RemoteTrack
	// sendErr, when set, fails subscription updates after recording them
	sendErr error
}

func newFakeRemoteTransport() *fakeRemoteTransport {
	return &fakeRemoteTransport{
		subscriptionUpdates: make(chan *livekit.UpdateDataSubscription, 16),
		published:           make(chan *RemoteTrack, 16),
		unpublished:         make(chan *RemoteTrack, 16),
	}
}

func (f *fakeRemoteTransport) SendUpdateSubscription(req *livekit.UpdateDataSubscription) error {
	f.subscriptionUpdates <- req
	return f.sendErr
}

func (f *fakeRemoteTransport) OnTrackReassigned(*RemoteTrack) {}

func (f *fakeRemoteTransport) OnTrackPublished(track *RemoteTrack) {
	f.published <- track
}

func (f *fakeRemoteTransport) OnTrackUnpublished(track *RemoteTrack) {
	f.unpublished <- track
}

func expectFrame(t *testing.T, stream *Stream) Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	frame, err := stream.Next(ctx)
	require.NoError(t, err)
	return frame
}

func expectNoFrame(t *testing.T, stream *Stream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := stream.Next(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func expectClosed(t *testing.T, stream *Stream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := stream.Next(ctx)
	require.ErrorIs(t, err, io.EOF)
}

// publishTrack simulates the SFU announcing a publication and returns the track handed to the
// application.
func publishTrack(t *testing.T, m *RemoteManager, transport *fakeRemoteTransport, publisherIdentity string, info Info) *RemoteTrack {
	t.Helper()
	m.handlePublicationUpdates(map[string][]Info{publisherIdentity: {info}})
	return expectEvent(t, transport.published)
}

func expectSubscriptionUpdate(t *testing.T, transport *fakeRemoteTransport) (livekit.TrackID, bool) {
	t.Helper()
	msg := expectEvent(t, transport.subscriptionUpdates)
	require.Len(t, msg.GetUpdates(), 1)
	update := msg.GetUpdates()[0]
	return livekit.TrackID(update.GetTrackSid()), update.GetSubscribe()
}

// assignHandle simulates the SFU assigning a subscriber handle.
func assignHandle(m *RemoteManager, handle trackHandle, sid livekit.TrackID) {
	m.HandleSubscriberHandles(&livekit.DataTrackSubscriberHandles{
		SubHandles: map[uint32]*livekit.DataTrackSubscriberHandles_PublishedDataTrack{
			uint32(handle): {TrackSid: string(sid)},
		},
	})
}

// subscribeAsync calls Subscribe on another goroutine and delivers its outcome on the returned channel.
func subscribeAsync(ctx context.Context, track *RemoteTrack, opts ...SubscribeOption) <-chan subscribeResult {
	result := make(chan subscribeResult, 1)
	go func() {
		stream, err := track.Subscribe(ctx, opts...)
		result <- subscribeResult{stream: stream, err: err}
	}()
	return result
}

// subscribeAndActivate subscribes, answers the SFU request with handle, and returns the stream.
func subscribeAndActivate(t *testing.T, m *RemoteManager, transport *fakeRemoteTransport, track *RemoteTrack, handle trackHandle) *Stream {
	t.Helper()
	result := subscribeAsync(context.Background(), track)

	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)
	require.Equal(t, track.Info().SID, sid)

	assignHandle(m, handle, sid)

	res := expectEvent(t, result)
	require.NoError(t, res.err)
	return res.stream
}

func rawPacket(t *testing.T, marker FrameMarker, handle trackHandle, sequence, frameNumber uint16, payload []byte, extensions Extensions) []byte {
	t.Helper()
	header := testHeader()
	marker.apply(&header)
	header.Handle = uint16(handle)
	header.SequenceNumber = sequence
	header.FrameNumber = frameNumber
	extensions.apply(&header)
	packet := dtp.Packet{Header: header, Payload: payload}
	raw, err := packet.Marshal()
	require.NoError(t, err)
	return raw
}

func singlePacket(t *testing.T, handle trackHandle, payload []byte, extensions Extensions) []byte {
	return rawPacket(t, FrameMarkerSingle, handle, 0, 0, payload, extensions)
}

// pushInterleavedTwoFramePair pushes Start(frame1), Start(frame2), Final(frame1), Final(frame2)
// through the manager to exercise the depacketizer's concurrent partial frame handling.
func pushInterleavedTwoFramePair(t *testing.T, m *RemoteManager, handle trackHandle, frameOne, frameOneStart uint16, frameOnePayloads [2][]byte, frameTwo, frameTwoStart uint16, frameTwoPayloads [2][]byte) {
	t.Helper()
	push := func(frameNumber, sequence uint16, marker FrameMarker, payload []byte) {
		m.HandlePacket(rawPacket(t, marker, handle, sequence, frameNumber, payload, Extensions{}))
	}
	push(frameOne, frameOneStart, FrameMarkerStart, frameOnePayloads[0])
	push(frameTwo, frameTwoStart, FrameMarkerStart, frameTwoPayloads[0])
	push(frameOne, frameOneStart+1, FrameMarkerFinal, frameOnePayloads[1])
	push(frameTwo, frameTwoStart+1, FrameMarkerFinal, frameTwoPayloads[1])
}

func TestRemotePipeline_ProcessPacket(t *testing.T) {
	const payloadLen = 1024
	pipeline := newRemotePipeline(false, nil, logger.GetLogger())

	header := testHeader()
	FrameMarkerSingle.apply(&header)
	packet := &dtp.Packet{Header: header, Payload: bytes.Repeat([]byte{0xab}, payloadLen)}

	frame, ok := pipeline.processPacket(packet, defaultMaxPartialFrames)
	require.True(t, ok, "should return a frame")
	require.Len(t, frame.Payload, payloadLen)
}

func TestRemoteManager_Shutdown(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "test"})
	pending := subscribeAsync(context.Background(), track)
	expectSubscriptionUpdate(t, transport)

	m.Shutdown()

	require.ErrorIs(t, expectEvent(t, pending).err, ErrDisconnected)
	require.False(t, track.IsPublished())
	expectEvent(t, track.Unpublished())
}

func TestRemoteManager_Subscribe(t *testing.T) {
	publisherIdentity, trackName, trackSID := "publisher", "track", livekit.TrackID("DTR_1234")
	subHandle := trackHandle(0x1234)

	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	// Simulate track published
	track := publishTrack(t, m, transport, publisherIdentity, Info{SID: trackSID, pubHandle: 1, Name: trackName})
	require.True(t, track.IsPublished())
	require.Equal(t, trackName, track.Info().Name)
	require.Equal(t, trackSID, track.Info().SID)
	require.Equal(t, publisherIdentity, track.PublisherIdentity())

	result := subscribeAsync(context.Background(), track)

	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)
	require.Equal(t, trackSID, sid)
	time.Sleep(20 * time.Millisecond)

	// Simulate SFU reply
	assignHandle(m, subHandle, trackSID)

	res := expectEvent(t, result)
	require.NoError(t, res.err)
	require.NotNil(t, res.stream)
}

func TestRemoteManager_TrackPublicationAddAndRemove(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID := livekit.TrackID("DTR_1234")

	// Simulate track published
	track := publishTrack(t, m, transport, "identity1", Info{SID: trackSID, pubHandle: 1, Name: "test"})
	require.Equal(t, trackSID, track.Info().SID)
	require.Equal(t, "test", track.Info().Name)
	require.True(t, track.IsPublished())

	// Simulate track unpublished
	m.handlePublicationUpdates(map[string][]Info{"identity1": nil})

	expectEvent(t, track.Unpublished())
	require.False(t, track.IsPublished())

	unpublished := expectEvent(t, transport.unpublished)
	require.Equal(t, trackSID, unpublished.Info().SID)
}

func TestRemoteManager_SfuPublicationUpdatesIdempotent(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	info := Info{SID: "DTR_1234", pubHandle: 1, Name: "test"}

	// Simulate three identical publication updates
	for range 3 {
		m.handlePublicationUpdates(map[string][]Info{"identity1": {info}})
	}

	expectEvent(t, transport.published)

	// No second publication should appear
	m.Shutdown()
	expectNoEvent(t, transport.published)
}

func TestRemoteManager_SidReassignmentDoesNotRepublish(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	pubHandle := trackHandle(7)
	oldSID, newSID := livekit.TrackID("DTR_1234"), livekit.TrackID("DTR_5678")

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: oldSID, pubHandle: pubHandle, Name: "test"})
	require.Equal(t, oldSID, track.Info().SID)

	// Simulate publisher full reconnect: same track, new SID
	m.handlePublicationUpdates(map[string][]Info{"id": {{SID: newSID, pubHandle: pubHandle, Name: "test"}}})

	// No publish/unpublish should appear
	m.Shutdown()
	expectNoEvent(t, transport.published)
	expectNoEvent(t, transport.unpublished)
	require.Equal(t, newSID, track.Info().SID)
}

func TestRemoteManager_SidReassignmentResubscribesActiveSubscription(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	pubHandle := trackHandle(7)
	oldSID, newSID := livekit.TrackID("DTR_1234"), livekit.TrackID("DTR_5678")
	oldSubHandle, newSubHandle := trackHandle(0x1001), trackHandle(0x1002)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: oldSID, pubHandle: pubHandle, Name: "test"})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, oldSubHandle)

	// Simulate publisher full reconnect: same track, new SID
	m.handlePublicationUpdates(map[string][]Info{"id": {{SID: newSID, pubHandle: pubHandle, Name: "test"}}})

	// Manager should re-subscribe under the new SID
	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)
	require.Equal(t, newSID, sid)
	require.Equal(t, newSID, track.Info().SID)
	require.True(t, track.IsPublished())

	// Simulate SFU assigning a new subscriber handle
	assignHandle(m, newSubHandle, newSID)

	// Frames received on the new handle reach the existing subscriber
	m.HandlePacket(singlePacket(t, newSubHandle, []byte{1, 2, 3, 4, 5}, Extensions{}))

	frame := expectFrame(t, stream)
	require.Equal(t, []byte{1, 2, 3, 4, 5}, frame.Payload)
}

func TestRemoteManager_SubscribeReceivesFrame(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Simulate receiving a single-frame packet
	m.HandlePacket(singlePacket(t, subHandle, []byte{1, 2, 3, 4, 5}, Extensions{}))

	frame := expectFrame(t, stream)
	require.Equal(t, []byte{1, 2, 3, 4, 5}, frame.Payload)
}

func TestRemoteManager_SubscribeWithE2EE(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport, Decryptor: func() Decryptor { return prefixStrippingDecryptor{} }})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published (with e2ee)
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test", UsesE2EE: true})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Simulate receiving an encrypted single-frame packet
	payload := append(bytes.Clone(testE2EEPrefix), 1, 2, 3, 4, 5)
	m.HandlePacket(singlePacket(t, subHandle, payload, Extensions{E2EE: &dtp.ExtensionE2EE{}}))

	// Payload should have fake encryption prefix stripped by decryptor
	frame := expectFrame(t, stream)
	require.Equal(t, []byte{1, 2, 3, 4, 5}, frame.Payload)
}

func TestRemoteManager_SubscribeFanOutToMultipleSubscribers(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// First subscriber triggers SFU interaction
	stream1 := subscribeAndActivate(t, m, transport, track, subHandle)

	// Additional subscribers attach directly (no further SFU interaction)
	stream2, err := track.Subscribe(context.Background())
	require.NoError(t, err)
	stream3, err := track.Subscribe(context.Background())
	require.NoError(t, err)
	expectNoEvent(t, transport.subscriptionUpdates)

	// Simulate receiving a single-frame packet
	m.HandlePacket(singlePacket(t, subHandle, []byte{1, 2, 3, 4, 5}, Extensions{}))

	// All subscribers should receive the same frame
	for _, stream := range []*Stream{stream1, stream2, stream3} {
		frame := expectFrame(t, stream)
		require.Equal(t, []byte{1, 2, 3, 4, 5}, frame.Payload)
	}
}

func TestRemoteManager_SubscribeUnknownTrackFails(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	// A track that is no longer published cannot be subscribed to
	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "test"})
	m.handlePublicationUpdates(map[string][]Info{"id": nil})
	expectEvent(t, transport.unpublished)

	_, err := track.Subscribe(context.Background())
	require.ErrorIs(t, err, ErrUnpublished)
}

// Should fail Subscribe with the error of a request that could not be sent, rather than time out.
func TestRemoteManager_SubscribeFailsWhenRequestNotSent(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID := livekit.TrackID("DTR_1234")

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe while the signal connection is down
	sendErr := errors.New("signal transport is not connected")
	transport.sendErr = sendErr
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := track.Subscribe(ctx)
	require.ErrorIs(t, err, sendErr)
	_, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)

	// Once the connection is back, subscribing requests the subscription again
	transport.sendErr = nil
	result := subscribeAsync(context.Background(), track)
	_, subscribe = expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)

	assignHandle(m, 0x1234, trackSID)
	res := expectEvent(t, result)
	require.NoError(t, res.err)
}

func TestRemoteManager_UnpublishTerminatesPendingSubscription(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID := livekit.TrackID("DTR_1234")

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe (enters pending state)
	result := subscribeAsync(context.Background(), track)
	_, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)

	// Simulate track unpublished before SFU assigns a handle
	m.handlePublicationUpdates(map[string][]Info{"id": nil})

	require.ErrorIs(t, expectEvent(t, result).err, ErrUnpublished)

	unpublished := expectEvent(t, transport.unpublished)
	require.Equal(t, trackSID, unpublished.Info().SID)
}

func TestRemoteManager_UnpublishTerminatesActiveSubscription(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Simulate track unpublished while subscription is active
	m.handlePublicationUpdates(map[string][]Info{"id": nil})

	expectClosed(t, stream)

	unpublished := expectEvent(t, transport.unpublished)
	require.Equal(t, trackSID, unpublished.Info().SID)
}

func TestRemoteManager_AllSubscribersDroppedTerminatesSfuSubscription(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Close the only subscriber
	stream.Close()

	// Manager should request SFU to unsubscribe
	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.False(t, subscribe)
	require.Equal(t, trackSID, sid)
}

// Should send the unsubscribe of the last subscriber before a concurrent resubscribe, so the SFU
// does not cancel the new subscription.
func TestRemoteManager_ResubscribeAfterLastSubscriberDroppedKeepsOrder(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	trackSID, subHandle := livekit.TrackID("DTR_1234"), trackHandle(0x1234)

	// Simulate track published
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test"})

	// Subscribe to the track
	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Hold the manager so closing the last subscriber stalls after ending the subscription
	m.mu.Lock()
	closed := make(chan struct{})
	go func() {
		stream.Close()
		close(closed)
	}()

	// The unsubscribe must not wait on the manager
	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.False(t, subscribe)
	require.Equal(t, trackSID, sid)

	// Subscribe again while the close is still in progress
	result := subscribeAsync(context.Background(), track)
	sid, subscribe = expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)
	require.Equal(t, trackSID, sid)

	m.mu.Unlock()
	expectEvent(t, closed)

	assignHandle(m, subHandle+1, trackSID)
	res := expectEvent(t, result)
	require.NoError(t, res.err)
}

// blockingDecryptor pauses the worker until release is closed, signaling entered first, so the
// test below can hold the previous subscription's worker mid-frame.
type blockingDecryptor struct{ entered, release chan struct{} }

func (d blockingDecryptor) Decrypt(payload []byte, _ dtp.ExtensionE2EE) ([]byte, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	return payload, nil
}

// Should not deliver frames of an ended subscription to the streams of a later one, even when its
// worker is still draining.
func TestRemoteManager_ResubscribeDoesNotReceivePreviousSubscriptionFrames(t *testing.T) {
	decryptor := blockingDecryptor{entered: make(chan struct{}, 1), release: make(chan struct{})}
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport, Decryptor: func() Decryptor { return decryptor }})

	trackSID := livekit.TrackID("DTR_1234")
	oldHandle, newHandle := trackHandle(0x1234), trackHandle(0x1235)
	e2ee := Extensions{E2EE: &dtp.ExtensionE2EE{}}

	// Simulate track published (with e2ee)
	track := publishTrack(t, m, transport, "id", Info{SID: trackSID, pubHandle: 1, Name: "test", UsesE2EE: true})

	// Subscribe, and pause the worker on a frame
	oldStream := subscribeAndActivate(t, m, transport, track, oldHandle)
	m.HandlePacket(singlePacket(t, oldHandle, []byte{1}, e2ee))
	expectEvent(t, decryptor.entered)

	// Close the only subscriber, ending the subscription
	oldStream.Close()
	_, subscribe := expectSubscriptionUpdate(t, transport)
	require.False(t, subscribe)

	// Subscribe again, then let the previous worker finish its frame
	newStream := subscribeAndActivate(t, m, transport, track, newHandle)
	close(decryptor.release)
	expectNoFrame(t, newStream)

	// The new subscription still receives its own frames
	m.HandlePacket(singlePacket(t, newHandle, []byte{2}, e2ee))
	frame := expectFrame(t, newStream)
	require.Equal(t, []byte{2}, frame.Payload)
}

// Should depacketize multiple interleaved partial frames when MaxPartialFrames is set before subscribe.
func TestRemoteManager_MaxPartialFramesSetBeforeSubscribe(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	subHandle := trackHandle(0x1234)
	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "test"})

	// Configure the track BEFORE any subscribe
	track.SetPipelineOptions(PipelineOptions{MaxPartialFrames: 3})

	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Two interleaved partial frames: Start(1), Start(2), Final(1), Final(2). With the default
	// MaxPartialFrames of 1 frame 1 would be evicted by frame 2; with 3 both frames coexist and emerge.
	pushInterleavedTwoFramePair(t, m, subHandle, 1, 0, [2][]byte{{0xa1}, {0xa2}}, 2, 100, [2][]byte{{0xb1}, {0xb2}})

	require.Equal(t, []byte{0xa1, 0xa2}, expectFrame(t, stream).Payload)
	require.Equal(t, []byte{0xb1, 0xb2}, expectFrame(t, stream).Payload)
}

// Should pick up MaxPartialFrames live on an already-active subscription.
func TestRemoteManager_MaxPartialFramesSetLive(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	subHandle := trackHandle(0x1234)
	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "test"})

	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Subscription is now active; flip the cap on the live pipeline
	track.SetPipelineOptions(PipelineOptions{MaxPartialFrames: 3})

	pushInterleavedTwoFramePair(t, m, subHandle, 1, 0, [2][]byte{{0xa1}, {0xa2}}, 2, 100, [2][]byte{{0xb1}, {0xb2}})

	require.Equal(t, []byte{0xa1, 0xa2}, expectFrame(t, stream).Payload)
	require.Equal(t, []byte{0xb1, 0xb2}, expectFrame(t, stream).Payload)
}

// Should drop the older partial frame by default (no MaxPartialFrames set).
func TestRemoteManager_DefaultDropsOlderPartialFrame(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	subHandle := trackHandle(0x1234)
	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "test"})

	stream := subscribeAndActivate(t, m, transport, track, subHandle)

	// Default cap of 1: Start(2) evicts Start(1), so Final(1) is unknown and only frame 2 makes it through
	pushInterleavedTwoFramePair(t, m, subHandle, 1, 0, [2][]byte{{0xa1}, {0xa2}}, 2, 100, [2][]byte{{0xb1}, {0xb2}})

	require.Equal(t, []byte{0xb1, 0xb2}, expectFrame(t, stream).Payload)
	expectNoFrame(t, stream)
}

func TestStream_DropsOldestWhenFull(t *testing.T) {
	stream := &Stream{buf: make([]Frame, 2), ready: make(chan struct{}, 1)}
	for i := byte(1); i <= 3; i++ {
		stream.push(Frame{Payload: []byte{i}})
	}
	require.Equal(t, []byte{2}, expectFrame(t, stream).Payload)
	require.Equal(t, []byte{3}, expectFrame(t, stream).Payload)
	expectNoFrame(t, stream)
	stream.close()
	expectClosed(t, stream)
}

func TestRemotePipeline_DropsEncryptedFrameWithoutDecryptor(t *testing.T) {
	pipeline := newRemotePipeline(true, nil, logger.GetLogger())

	header := testHeader()
	FrameMarkerSingle.apply(&header)
	Extensions{E2EE: &dtp.ExtensionE2EE{}}.apply(&header)
	packet := &dtp.Packet{Header: header, Payload: []byte{1, 2, 3, 4, 5}}

	_, ok := pipeline.processPacket(packet, defaultMaxPartialFrames)
	require.False(t, ok)
}

func TestRemoteManager_SubscribeEncryptedTrackWithoutDecryptorFails(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})

	track := publishTrack(t, m, transport, "id", Info{SID: "DTR_1234", pubHandle: 1, Name: "secure", UsesE2EE: true})

	_, err := track.Subscribe(context.Background())
	require.ErrorIs(t, err, ErrEncryptionDisabled)
	expectNoEvent(t, transport.subscriptionUpdates)
}
