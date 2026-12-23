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

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"

	"github.com/livekit/server-sdk-go/v2/signalling"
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
		addRTX bool
		// expected RTX payload type -> fmtp in the video m-line
		rtx map[uint8]string
	}{
		{
			name:   "adds no RTX when not asked to",
			codecs: []webrtc.RTPCodecParameters{opus, vp8, h264},
			rtx:    map[uint8]string{},
		},
		{
			name:   "adds RTX for each video codec",
			codecs: []webrtc.RTPCodecParameters{opus, vp8, h264},
			addRTX: true,
			rtx:    map[uint8]string{97: "apt=96", 109: "apt=108"},
		},
		{
			name:   "keeps RTX given by the caller",
			codecs: []webrtc.RTPCodecParameters{vp8, rtx(120, "apt=96"), h264},
			addRTX: true,
			rtx:    map[uint8]string{120: "apt=96", 109: "apt=108"},
		},
		{
			name:   "keeps RTX given by the caller with more parameters and adds plain RTX",
			codecs: []webrtc.RTPCodecParameters{vp8, rtx(120, "apt=96;rtx-time=200")},
			addRTX: true,
			rtx:    map[uint8]string{97: "apt=96", 120: "apt=96;rtx-time=200"},
		},
		{
			name: "skips RTX after payload type 127",
			codecs: []webrtc.RTPCodecParameters{vp8, {
				RTPCodecCapability: h264.RTPCodecCapability,
				PayloadType:        127,
			}},
			addRTX: true,
			rtx:    map[uint8]string{97: "apt=96"},
		},
		{
			name: "skips RTX when the next payload type is taken",
			codecs: []webrtc.RTPCodecParameters{vp8, {
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000},
				PayloadType:        97,
			}},
			addRTX: true,
			rtx:    map[uint8]string{98: "apt=97"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			offer := videoOffer(t, PCTransportParams{Codecs: tc.codecs, RTXForCodecs: tc.addRTX})
			require.Equal(t, tc.rtx, videoRTXCodecs(t, offer))
		})
	}
}

func TestWithCodecsRTXReplacesRTXWithoutPayloadType(t *testing.T) {
	// WithCodecs gives video/rtx no payload type, so it cannot stand for VP8's RTX
	p := &connParams{ConnectParams: &signalling.ConnectParams{}}
	WithCodecs([]livekit.Codec{
		{Mime: webrtc.MimeTypeVP8},
		{Mime: webrtc.MimeTypeRTX, FmtpLine: "apt=96"},
	}, CodecsWithRTX())(p)

	offer := videoOffer(t, PCTransportParams{Codecs: p.Codecs, RTXForCodecs: p.RTXForCodecs})
	require.Equal(t, map[uint8]string{97: "apt=96"}, videoRTXCodecs(t, offer))
}

func TestNewPCTransportCodecsDefaultVideoFeedback(t *testing.T) {
	codecs := []webrtc.RTPCodecParameters{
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
	}

	tests := []struct {
		name            string
		defaultFeedback bool
		// expected feedback of the codec given without feedback (96) and with feedback (98)
		vp8, vp9 []string
	}{
		{
			name: "adds no feedback when not asked to",
			vp8:  []string{"nack", "nack pli", "transport-cc"},
			vp9:  []string{"nack", "nack pli", "transport-cc"},
		},
		{
			name:            "adds the default feedback to a codec given without",
			defaultFeedback: true,
			vp8:             []string{"goog-remb", "ccm fir", "nack", "nack pli", "transport-cc"},
			vp9:             []string{"nack", "nack pli", "transport-cc"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			offer := videoOffer(t, PCTransportParams{Codecs: codecs, DefaultVideoFeedback: tc.defaultFeedback})

			var parsed sdp.SessionDescription
			require.NoError(t, parsed.UnmarshalString(offer))
			feedback := func(pt uint8) []string {
				codec, err := parsed.GetCodecForPayloadType(pt)
				require.NoError(t, err)
				return codec.RTCPFeedback
			}
			require.Equal(t, tc.vp8, feedback(96))
			require.Equal(t, tc.vp9, feedback(98))
		})
	}
}

func TestWithCodecsOptions(t *testing.T) {
	codecs := []livekit.Codec{{Mime: webrtc.MimeTypeVP8}}

	tests := []struct {
		name                 string
		opts                 []CodecsOption
		rtx, defaultFeedback bool
	}{
		{name: "no options"},
		{name: "RTX", opts: []CodecsOption{CodecsWithRTX()}, rtx: true},
		{name: "default video feedback", opts: []CodecsOption{CodecsWithDefaultVideoFeedback()}, defaultFeedback: true},
		{name: "both", opts: []CodecsOption{CodecsWithRTX(), CodecsWithDefaultVideoFeedback()}, rtx: true, defaultFeedback: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &connParams{ConnectParams: &signalling.ConnectParams{}}
			WithCodecs(codecs, tc.opts...)(p)
			require.Len(t, p.Codecs, 1)
			require.Equal(t, tc.rtx, p.RTXForCodecs)
			require.Equal(t, tc.defaultFeedback, p.DefaultVideoFeedbackForCodecs)
		})
	}
}

// videoOffer creates a transport with params and returns its offer for one video transceiver.
func videoOffer(t *testing.T, params PCTransportParams) string {
	t.Helper()

	transport, err := NewPCTransport(params)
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
	return offer.SDP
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
