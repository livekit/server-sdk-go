package media

import (
	"math"

	"github.com/livekit/media-sdk"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"go.uber.org/atomic"
)

// RFC 6464 audio levels are expressed in -dBov: 0 is the loudest, 127 is silence.
const silentAudioLevel = 127

// pcm16AudioLevel returns the RFC 6464 audio level of a frame, computed from its RMS.
func pcm16AudioLevel(frame media.PCM16Sample) uint8 {
	if len(frame) == 0 {
		return silentAudioLevel
	}

	var sumSquares float64
	for _, s := range frame {
		v := float64(s)
		sumSquares += v * v
	}
	if sumSquares == 0 {
		return silentAudioLevel
	}

	rms := math.Sqrt(sumSquares / float64(len(frame)))
	level := math.Round(-20 * math.Log10(rms/-math.MinInt16))
	return uint8(min(max(level, 0), silentAudioLevel))
}

func audioLevelExtensionID(extensions []webrtc.RTPHeaderExtensionParameter) uint8 {
	for _, ext := range extensions {
		if ext.URI == sdp.AudioLevelURI {
			return uint8(ext.ID)
		}
	}
	return 0
}

// audioLevelContext hands the bound track a write stream that stamps the audio level on every packet.
type audioLevelContext struct {
	webrtc.TrackLocalContext
	writer webrtc.TrackLocalWriter
}

func (c *audioLevelContext) WriteStream() webrtc.TrackLocalWriter {
	return c.writer
}

type audioLevelWriter struct {
	webrtc.TrackLocalWriter
	extensionID uint8
	level       *atomic.Uint32
}

// The header is cloned because the track reuses it across its bindings, and each binding negotiates its own extension ID.
func (w *audioLevelWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	data, err := rtp.AudioLevelExtension{Level: uint8(w.level.Load())}.Marshal()
	if err != nil {
		return 0, err
	}

	h := header.Clone()
	if err := h.SetExtension(w.extensionID, data); err != nil {
		return 0, err
	}
	return w.TrackLocalWriter.WriteRTP(&h, payload)
}
