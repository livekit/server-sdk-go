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
	"testing"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"

	"github.com/livekit/server-sdk-go/v2/internal/hooks"
)

func TestHooksSetConnParams(t *testing.T) {
	var p connParams
	hooks.WithSignalObserver.(func(func(*livekit.SignalResponse)) ConnectOption)(func(*livekit.SignalResponse) {})(&p)
	hooks.WithDataPacketInterceptor.(func(func(livekit.DataPacket_Kind, []byte) bool) ConnectOption)(func(livekit.DataPacket_Kind, []byte) bool { return true })(&p)
	require.NotNil(t, p.signalObserver)
	require.NotNil(t, p.dataPacketInterceptor)
}

func TestDataPacketInterceptorTakesPacket(t *testing.T) {
	var gotKind livekit.DataPacket_Kind
	var gotData []byte
	e := &RTCEngine{dataPacketInterceptor: func(kind livekit.DataPacket_Kind, data []byte) bool {
		gotKind, gotData = kind, data
		return true // the engine has no handler, so it must not handle the packet
	}}
	raw, err := proto.Marshal(&livekit.DataPacket{Value: &livekit.DataPacket_User{User: &livekit.UserPacket{Payload: []byte("x")}}})
	require.NoError(t, err)
	e.dataPacketHandler(livekit.DataPacket_LOSSY)(webrtc.DataChannelMessage{Data: raw})
	require.Equal(t, livekit.DataPacket_LOSSY, gotKind)
	require.Equal(t, raw, gotData)
}

type countingSignalHandler struct{ n int }

func (h *countingSignalHandler) SetLogger(protoLogger.Logger)      {}
func (h *countingSignalHandler) HandleMessage(proto.Message) error { h.n++; return nil }

func TestObservedSignalHandler(t *testing.T) {
	inner := &countingSignalHandler{}
	var seen *livekit.SignalResponse
	h := observedSignalHandler{SignalHandler: inner, observe: func(r *livekit.SignalResponse) { seen = r }}
	msg := &livekit.SignalResponse{Message: &livekit.SignalResponse_Pong{Pong: 1}}
	require.NoError(t, h.HandleMessage(msg))
	require.Same(t, msg, seen)
	require.Equal(t, 1, inner.n)
}
