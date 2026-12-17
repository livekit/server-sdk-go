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

// Package protocodecs returns github.com/livekit/protocol/codecs parameters as
// pion/webrtc/v5 types. protocol defines them with pion/webrtc/v4 types.
package protocodecs

import (
	"github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/livekit"
	webrtcv4 "github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v5"
)

// ToWebrtcCodecParameters is codecs.ToWebrtcCodecParameters with a webrtc/v5 result.
func ToWebrtcCodecParameters(codec *livekit.Codec) webrtc.RTPCodecParameters {
	return toV5(codecs.ToWebrtcCodecParameters(codec))
}

func toV5(p webrtcv4.RTPCodecParameters) webrtc.RTPCodecParameters {
	var feedback []webrtc.RTCPFeedback
	if p.RTCPFeedback != nil {
		feedback = make([]webrtc.RTCPFeedback, len(p.RTCPFeedback))
		for i, fb := range p.RTCPFeedback {
			feedback[i] = webrtc.RTCPFeedback{Type: fb.Type, Parameter: fb.Parameter}
		}
	}
	return webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     p.MimeType,
			ClockRate:    p.ClockRate,
			Channels:     p.Channels,
			SDPFmtpLine:  p.SDPFmtpLine,
			RTCPFeedback: feedback,
		},
		PayloadType: webrtc.PayloadType(p.PayloadType),
	}
}
