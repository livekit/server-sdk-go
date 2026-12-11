package media

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	pmediav4 "github.com/pion/webrtc/v4/pkg/media"
	pmedia "github.com/pion/webrtc/v5/pkg/media"
	"github.com/stretchr/testify/require"
)

type recordingSampleWriter struct {
	samples []pmedia.Sample
}

func (r *recordingSampleWriter) WriteSample(sample pmedia.Sample) error {
	r.samples = append(r.samples, sample)
	return nil
}

func TestWebrtcV4SampleWriter(t *testing.T) {
	rec := &recordingSampleWriter{}
	in := pmediav4.Sample{
		Data:               []byte{1, 2, 3},
		Timestamp:          time.Unix(1, 2),
		Duration:           20 * time.Millisecond,
		PacketTimestamp:    960,
		PrevDroppedPackets: 2,
		Metadata:           "meta",
		RTPHeaders:         []*rtp.Header{{SequenceNumber: 7}},
	}

	require.NoError(t, webrtcV4SampleWriter{rec}.WriteSample(in))
	require.Len(t, rec.samples, 1)
	require.Equal(t, pmedia.Sample(in), rec.samples[0])
}
