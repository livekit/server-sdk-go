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

// Internal, low-level API for bridging.
//
// # Stability
//
// This package has no stability guarantee. Any API in it may change or be
// removed in any release, including patch releases, without notice. It is
// not part of the compatibility promise of server-sdk-go.
//
package bridge

import (
	"github.com/livekit/protocol/livekit"

	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/internal/hooks"
)

// Invokes the provided callback with every signal response received before
// being processed.
//
// The callback should never modify the fields of the message; doing so is
// considered undefined behavior.
//
func WithSignalObserver(fn func(*livekit.SignalResponse)) lksdk.ConnectOption {
	return hooks.WithSignalObserver.(func(func(*livekit.SignalResponse)) lksdk.ConnectOption)(fn)
}

// Invokes the provided callback with every data packet received, before it is
// processed. Returning true consumes the packet.
func WithDataPacketInterceptor(fn func(kind livekit.DataPacket_Kind, raw []byte) bool) lksdk.ConnectOption {
	return hooks.WithDataPacketInterceptor.(func(func(livekit.DataPacket_Kind, []byte) bool) lksdk.ConnectOption)(fn)
}
