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
