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
	"context"

	dtp "github.com/livekit/protocol/datatrack"
)

// The functions in this file are for package bridge. They are package-level
// functions, not methods, so that the aliased types in package datatrack get
// no new exported methods.

// WithDeclaredE2EE publishes the track as encrypted without an encryptor. The
// packets must already carry the E2EE extension.
func WithDeclaredE2EE() PublishOption {
	return func(options *PublishOptions) {
		options.declaredE2EE = true
	}
}

// SubscribeRaw subscribes to t and gives each packet to sink, without the frame
// pipeline. It needs no decryptor. sink runs on the goroutine of the data
// channel, without the track lock, so it can get one more packet after stop
// returns. stop ends the subscription.
func SubscribeRaw(ctx context.Context, t *RemoteTrack, sink func(dtp.Packet)) (stop func(), err error) {
	setSink := func(sink func(dtp.Packet)) {
		t.mu.Lock()
		t.rawSink = sink
		t.mu.Unlock()
	}
	setSink(sink)
	stream, err := t.Subscribe(ctx, WithBufferSize(1))
	if err != nil {
		setSink(nil)
		return nil, err
	}
	return func() {
		setSink(nil)
		stream.Close()
	}, nil
}

// WriteRawPacket sends one packet on t. The SDK sets only the handle of t. A
// track must use TryPush or WriteRawPacket, not both: the sequence numbers come
// from the packets.
func WriteRawPacket(t *LocalTrack, packet dtp.Packet) error {
	t.mu.Lock()
	state := t.state
	t.mu.Unlock()
	switch state {
	case stateRepublishing:
		return ErrQueueFull
	case stateUnpublished:
		return ErrUnpublished
	}
	packet.Handle = uint16(t.handle)
	buf, err := packet.Marshal()
	if err != nil {
		return err
	}
	t.manager.params.Transport.SendFrame(FramePackets{buf})
	return nil
}
