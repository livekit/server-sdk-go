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

package protocodecs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/livekit"
)

func TestToWebrtcCodecParameters(t *testing.T) {
	for _, mime := range []string{"audio/opus", "audio/red", "audio/PCMU", "video/VP8", "video/VP9", "video/H264", "video/AV1", "video/rtx"} {
		t.Run(mime, func(t *testing.T) {
			codec := &livekit.Codec{Mime: mime}
			want := codecs.ToWebrtcCodecParameters(codec)
			got := ToWebrtcCodecParameters(codec)

			require.NotEmpty(t, got.MimeType)
			require.Equal(t, want.MimeType, got.MimeType)
			require.Equal(t, want.ClockRate, got.ClockRate)
			require.Equal(t, want.Channels, got.Channels)
			require.Equal(t, want.SDPFmtpLine, got.SDPFmtpLine)
			require.Equal(t, uint8(want.PayloadType), uint8(got.PayloadType))
			require.Len(t, got.RTCPFeedback, len(want.RTCPFeedback))
			for i := range want.RTCPFeedback {
				require.Equal(t, want.RTCPFeedback[i].Type, got.RTCPFeedback[i].Type)
				require.Equal(t, want.RTCPFeedback[i].Parameter, got.RTCPFeedback[i].Parameter)
			}
		})
	}

	t.Run("unknown codec", func(t *testing.T) {
		got := ToWebrtcCodecParameters(&livekit.Codec{Mime: "video/unknown"})
		require.Empty(t, got.MimeType)
		require.Nil(t, got.RTCPFeedback)
	})
}
