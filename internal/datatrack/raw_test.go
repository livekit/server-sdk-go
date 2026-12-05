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
	"testing"

	dtp "github.com/livekit/protocol/datatrack"
	"github.com/livekit/protocol/livekit"
	"github.com/stretchr/testify/require"
)

func TestWithDeclaredE2EE(t *testing.T) {
	transport := newFakeLocalTransport()
	m := NewLocalManager(LocalManagerParams{Transport: transport})

	options := PublishOptions{Name: "secure"}
	WithDeclaredE2EE()(&options)
	result := make(chan publishResult, 1)
	go func() {
		track, err := m.Publish(context.Background(), options)
		result <- publishResult{track: track, err: err}
	}()
	request := expectEvent(t, transport.publishRequests)
	require.Equal(t, livekit.Encryption_GCM, request.GetEncryption())
	m.HandlePublishResponse(accepted(request, "DTR_1"))
	require.NoError(t, expectEvent(t, result).err)
}

func TestSubscribeRaw_EncryptedTrackWithoutDecryptor(t *testing.T) {
	transport := newFakeRemoteTransport()
	m := NewRemoteManager(RemoteManagerParams{Transport: transport})
	track := publishTrack(t, m, transport, "publisher", Info{SID: "DTR_1", pubHandle: 1, Name: "secure", UsesE2EE: true})

	packets := make(chan dtp.Packet, 4)
	result := make(chan error, 1)
	var stop func()
	go func() {
		var err error
		stop, err = SubscribeRaw(context.Background(), track, func(p dtp.Packet) { packets <- p })
		result <- err
	}()
	sid, subscribe := expectSubscriptionUpdate(t, transport)
	require.True(t, subscribe)
	assignHandle(m, 7, sid)
	require.NoError(t, expectEvent(t, result))

	e2ee := dtp.NewExtensionE2EE(3, [dtp.ExtensionE2EEIVLength]byte{1})
	m.HandlePacket(singlePacket(t, 7, []byte("sealed"), Extensions{E2EE: e2ee}))
	packet := expectEvent(t, packets)
	require.Equal(t, []byte("sealed"), packet.Payload)
	require.Equal(t, *e2ee, *extensionsOf(&packet.Header).E2EE)

	stop()
	_, subscribe = expectSubscriptionUpdate(t, transport)
	require.False(t, subscribe)
}

func TestWriteRawPacket(t *testing.T) {
	transport := newFakeLocalTransport()
	m := NewLocalManager(LocalManagerParams{Transport: transport})

	result := make(chan publishResult, 1)
	go func() {
		track, err := m.Publish(context.Background(), PublishOptions{Name: "raw"})
		result <- publishResult{track: track, err: err}
	}()
	request := expectEvent(t, transport.publishRequests)
	m.HandlePublishResponse(accepted(request, "DTR_1"))
	res := expectEvent(t, result)
	require.NoError(t, res.err)

	header := testHeader()
	header.Handle = 99
	header.SequenceNumber = 42
	require.NoError(t, WriteRawPacket(res.track, dtp.Packet{Header: header, Payload: []byte("raw")}))
	packets := expectEvent(t, transport.frames)
	require.Len(t, packets, 1)
	packet, err := parsePacket(packets[0])
	require.NoError(t, err)
	require.Equal(t, uint16(res.track.handle), packet.Handle)
	require.Equal(t, uint16(42), packet.SequenceNumber)
	require.Equal(t, []byte("raw"), packet.Payload)

	res.track.Unpublish()
	require.ErrorIs(t, WriteRawPacket(res.track, dtp.Packet{Header: header}), ErrUnpublished)
}
