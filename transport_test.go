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
	"strconv"
	"strings"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"

	protoLogger "github.com/livekit/protocol/logger"
)

func TestNewPCTransportCodecsRTX(t *testing.T) {
	vp8 := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
		PayloadType:        96,
	}
	h264 := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			ClockRate:   90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		},
		PayloadType: 108,
	}
	opus := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
		PayloadType:        111,
	}
	rtx := func(pt webrtc.PayloadType, apt string) webrtc.RTPCodecParameters {
		return webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: apt},
			PayloadType:        pt,
		}
	}

	tests := []struct {
		name   string
		codecs []webrtc.RTPCodecParameters
		// expected RTX payload type -> fmtp in the video m-line
		rtx map[uint8]string
	}{
		{
			name:   "adds RTX for each video codec",
			codecs: []webrtc.RTPCodecParameters{opus, vp8, h264},
			rtx:    map[uint8]string{97: "apt=96", 109: "apt=108"},
		},
		{
			name:   "keeps RTX given by the caller",
			codecs: []webrtc.RTPCodecParameters{vp8, rtx(120, "apt=96"), h264},
			rtx:    map[uint8]string{120: "apt=96", 109: "apt=108"},
		},
		{
			name: "skips RTX when the next payload type is taken",
			codecs: []webrtc.RTPCodecParameters{vp8, {
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000},
				PayloadType:        97,
			}},
			rtx: map[uint8]string{98: "apt=97"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			transport, err := NewPCTransport(PCTransportParams{Codecs: tc.codecs})
			require.NoError(t, err)
			transport.SetLogger(protoLogger.GetLogger())
			t.Cleanup(func() { require.NoError(t, transport.Close()) })

			pc := transport.PeerConnection()
			_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionSendonly,
			})
			require.NoError(t, err)

			offer, err := pc.CreateOffer(nil)
			require.NoError(t, err)

			require.Equal(t, tc.rtx, videoRTXCodecs(t, offer.SDP))
		})
	}
}

func TestNewPCTransportCodecsDefaultVideoFeedback(t *testing.T) {
	transport, err := NewPCTransport(PCTransportParams{Codecs: []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
			PayloadType:        96,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:     webrtc.MimeTypeVP9,
				ClockRate:    90000,
				RTCPFeedback: []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBNACK}},
			},
			PayloadType: 98,
		},
	}})
	require.NoError(t, err)
	transport.SetLogger(protoLogger.GetLogger())
	t.Cleanup(func() { require.NoError(t, transport.Close()) })

	pc := transport.PeerConnection()
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)

	var parsed sdp.SessionDescription
	require.NoError(t, parsed.UnmarshalString(offer.SDP))

	feedback := func(pt uint8) []string {
		codec, err := parsed.GetCodecForPayloadType(pt)
		require.NoError(t, err)
		return codec.RTCPFeedback
	}
	// a codec given without feedback gets the same feedback as with RegisterDefaultCodecs
	require.Equal(t, []string{"goog-remb", "ccm fir", "nack", "nack pli", "transport-cc"}, feedback(96))
	// feedback given by the caller is kept
	require.Equal(t, []string{"nack", "nack pli", "transport-cc"}, feedback(98))
	// RTX gets no codec-level feedback of its own
	require.Equal(t, []string{"nack", "nack pli", "transport-cc"}, feedback(97))
}

// videoRTXCodecs returns the RTX payload types of the offer's video m-line, with their fmtp.
func videoRTXCodecs(t *testing.T, offer string) map[uint8]string {
	t.Helper()

	var parsed sdp.SessionDescription
	require.NoError(t, parsed.UnmarshalString(offer))

	rtx := make(map[uint8]string)
	for _, md := range parsed.MediaDescriptions {
		if md.MediaName.Media != "video" {
			continue
		}
		for _, format := range md.MediaName.Formats {
			pt, err := strconv.ParseUint(format, 10, 8)
			require.NoError(t, err)
			codec, err := parsed.GetCodecForPayloadType(uint8(pt))
			require.NoError(t, err)
			if strings.EqualFold(codec.Name, "rtx") {
				rtx[codec.PayloadType] = codec.Fmtp
			}
		}
	}
	return rtx
}
