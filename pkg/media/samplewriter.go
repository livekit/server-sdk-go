package media

import (
	pmediav4 "github.com/pion/webrtc/v4/pkg/media"
	pmedia "github.com/pion/webrtc/v5/pkg/media"
)

type sampleWriter interface {
	WriteSample(sample pmedia.Sample) error
}

// webrtcV4SampleWriter lets media-sdk, which writes pion/webrtc/v4 samples,
// write to a pion/webrtc/v5 track.
type webrtcV4SampleWriter struct {
	w sampleWriter
}

func (w webrtcV4SampleWriter) WriteSample(sample pmediav4.Sample) error {
	return w.w.WriteSample(pmedia.Sample(sample))
}
