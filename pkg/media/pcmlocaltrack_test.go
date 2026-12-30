package media

import (
	"fmt"
	"testing"

	"github.com/livekit/protocol/logger"
	"github.com/stretchr/testify/require"
)

// The opus encoder writes to a 48 kHz track, so it must always be configured
// for 48 kHz and the PCM must be resampled to that rate first. Configuring it
// with the source rate fails for 44.1 kHz (not an Opus rate) and silently skips
// resampling for 16/24 kHz.
func TestEncryptedPCMLocalTrackOpusSampleRate(t *testing.T) {
	encryptor := NewCustomEncryptor(func(payload []byte) ([]byte, error) {
		return payload, nil
	})

	for _, sourceSampleRate := range []int{44100, 24000, 16000} {
		t.Run(fmt.Sprintf("%dHz", sourceSampleRate), func(t *testing.T) {
			track, err := NewPCMLocalTrack(sourceSampleRate, 1, logger.GetLogger(), WithEncryptor(encryptor))
			require.NoError(t, err)
			require.Equal(t, DefaultOpusSampleRate, track.opusWriter.SampleRate())
			require.Equal(t, DefaultOpusSampleRate, track.pcmWriter.SampleRate())
			// The source samples are resampled from the source rate up to 48 kHz.
			require.Equal(t, sourceSampleRate, track.resampledPCMWriter.SampleRate())
		})
	}
}
