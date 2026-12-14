package media

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/livekit/media-sdk"
	"github.com/livekit/protocol/logger"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

func sineFrame(samples int, amplitude float64) media.PCM16Sample {
	frame := make(media.PCM16Sample, samples)
	for i := range frame {
		frame[i] = int16(amplitude * math.Sin(2*math.Pi*440*float64(i)/48000))
	}
	return frame
}

func TestPCM16AudioLevel(t *testing.T) {
	require.EqualValues(t, silentAudioLevel, pcm16AudioLevel(nil))
	require.EqualValues(t, silentAudioLevel, pcm16AudioLevel(make(media.PCM16Sample, 960)))

	fullScale := make(media.PCM16Sample, 960)
	for i := range fullScale {
		fullScale[i] = math.MinInt16
	}
	require.EqualValues(t, 0, pcm16AudioLevel(fullScale))

	// A full-scale sine has an RMS of -3 dBov, and each halving of amplitude lowers it by 6 dB.
	require.EqualValues(t, 3, pcm16AudioLevel(sineFrame(4800, math.MaxInt16)))
	require.EqualValues(t, 9, pcm16AudioLevel(sineFrame(4800, math.MaxInt16/2)))
	require.EqualValues(t, 23, pcm16AudioLevel(sineFrame(4800, math.MaxInt16/10)))
}

type capturedPacket struct {
	header  rtp.Header
	payload []byte
}

type captureWriter struct {
	mu      sync.Mutex
	packets []capturedPacket
}

func (w *captureWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.packets = append(w.packets, capturedPacket{header: header.Clone(), payload: payload})
	return len(payload), nil
}

func (w *captureWriter) Write(b []byte) (int, error) {
	return len(b), nil
}

func (w *captureWriter) levels(t *testing.T, extensionID uint8) []uint8 {
	w.mu.Lock()
	defer w.mu.Unlock()

	levels := make([]uint8, 0, len(w.packets))
	for _, p := range w.packets {
		data := p.header.GetExtension(extensionID)
		require.NotEmpty(t, data, "packet is missing the audio level extension")
		var ext rtp.AudioLevelExtension
		require.NoError(t, ext.Unmarshal(data))
		levels = append(levels, ext.Level)
	}
	return levels
}

type fakeTrackContext struct {
	extensions []webrtc.RTPHeaderExtensionParameter
	writer     webrtc.TrackLocalWriter
}

func (c *fakeTrackContext) CodecParameters() []webrtc.RTPCodecParameters {
	return []webrtc.RTPCodecParameters{{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
		PayloadType:        111,
	}}
}

func (c *fakeTrackContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter {
	return c.extensions
}

func (c *fakeTrackContext) SSRC() webrtc.SSRC                       { return 1234 }
func (c *fakeTrackContext) SSRCRetransmission() webrtc.SSRC         { return 0 }
func (c *fakeTrackContext) SSRCForwardErrorCorrection() webrtc.SSRC { return 0 }
func (c *fakeTrackContext) WriteStream() webrtc.TrackLocalWriter    { return c.writer }
func (c *fakeTrackContext) ID() string                              { return "fake" }
func (c *fakeTrackContext) RTCPReader() interceptor.RTCPReader      { return nil }

func TestPCMLocalTrackSendsAudioLevel(t *testing.T) {
	const extensionID = 5

	writer := &captureWriter{}
	track, err := NewPCMLocalTrack(48000, 1, logger.GetLogger())
	require.NoError(t, err)
	defer track.Close()

	_, err = track.Bind(&fakeTrackContext{
		extensions: []webrtc.RTPHeaderExtensionParameter{{URI: sdp.AudioLevelURI, ID: extensionID}},
		writer:     writer,
	})
	require.NoError(t, err)

	// With nothing queued the track sends silence.
	require.Eventually(t, func() bool {
		levels := writer.levels(t, extensionID)
		return len(levels) > 0 && levels[len(levels)-1] == silentAudioLevel
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, track.WriteSample(sineFrame(48000/2, math.MaxInt16/2)))
	require.Eventually(t, func() bool {
		levels := writer.levels(t, extensionID)
		return levels[len(levels)-1] == 9
	}, 2*time.Second, 10*time.Millisecond)

	// Once the queue drains the level returns to silence.
	require.Eventually(t, func() bool {
		levels := writer.levels(t, extensionID)
		return levels[len(levels)-1] == silentAudioLevel
	}, 2*time.Second, 10*time.Millisecond)
}

func TestPCMLocalTrackWithoutAudioLevelExtension(t *testing.T) {
	writer := &captureWriter{}
	track, err := NewPCMLocalTrack(48000, 1, logger.GetLogger())
	require.NoError(t, err)
	defer track.Close()

	_, err = track.Bind(&fakeTrackContext{writer: writer})
	require.NoError(t, err)

	require.NoError(t, track.WriteSample(sineFrame(4800, math.MaxInt16/2)))
	require.Eventually(t, func() bool {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		return len(writer.packets) > 0
	}, 2*time.Second, 10*time.Millisecond)

	writer.mu.Lock()
	defer writer.mu.Unlock()
	for _, p := range writer.packets {
		require.False(t, p.header.Extension)
	}
}

// overrideLevelWriter stands in for a caller's interceptor, which pion runs on the bound write stream.
type overrideLevelWriter struct {
	webrtc.TrackLocalWriter
	extensionID uint8
	level       uint8
}

func (w *overrideLevelWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	data, err := rtp.AudioLevelExtension{Level: w.level}.Marshal()
	if err != nil {
		return 0, err
	}
	if err := header.SetExtension(w.extensionID, data); err != nil {
		return 0, err
	}
	return w.TrackLocalWriter.WriteRTP(header, payload)
}

func TestPCMLocalTrackInterceptorAudioLevelWins(t *testing.T) {
	const (
		extensionID   = 5
		callerLevel   = 42
		expectedCount = 1
	)

	writer := &captureWriter{}
	track, err := NewPCMLocalTrack(48000, 1, logger.GetLogger())
	require.NoError(t, err)
	defer track.Close()

	_, err = track.Bind(&fakeTrackContext{
		extensions: []webrtc.RTPHeaderExtensionParameter{{URI: sdp.AudioLevelURI, ID: extensionID}},
		writer:     &overrideLevelWriter{TrackLocalWriter: writer, extensionID: extensionID, level: callerLevel},
	})
	require.NoError(t, err)

	require.NoError(t, track.WriteSample(sineFrame(4800, math.MaxInt16/2)))
	require.Eventually(t, func() bool {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		return len(writer.packets) >= 5
	}, 2*time.Second, 10*time.Millisecond)

	for _, level := range writer.levels(t, extensionID) {
		require.EqualValues(t, callerLevel, level)
	}

	writer.mu.Lock()
	defer writer.mu.Unlock()
	for _, p := range writer.packets {
		require.Len(t, p.header.GetExtensionIDs(), expectedCount)
	}
}
