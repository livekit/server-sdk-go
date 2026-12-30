// Copyright 2023 LiveKit, Inc.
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
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bep/debounce"
	"github.com/pion/dtls/v4"
	dtlsElliptic "github.com/pion/dtls/v4/pkg/crypto/elliptic"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5"
	"golang.org/x/net/proxy"

	lkinterceptor "github.com/livekit/mediatransportutil/pkg/interceptor"
	"github.com/livekit/mediatransportutil/pkg/pacer"
	protoLogger "github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/pionlogger"
	lksdp "github.com/livekit/protocol/sdp"
	sdkinterceptor "github.com/livekit/server-sdk-go/v2/pkg/interceptor"
)

// defaultDTLSEllipticCurves puts X25519MLKEM768 first. pion's client default
// puts X25519 first, so a server that prefers X25519MLKEM768 answers with a
// HelloRetryRequest, which costs one extra round trip in the handshake.
//
// The X25519MLKEM768 key share adds about 1.2 KB to the first ClientHello,
// so it no longer fits in one datagram and is sent in fragments. A server
// that drops a fragmented first ClientHello fails the handshake.
var defaultDTLSEllipticCurves = []dtlsElliptic.Curve{
	dtlsElliptic.X25519MLKEM768,
	dtlsElliptic.X25519,
	dtlsElliptic.P256,
	dtlsElliptic.P384,
}

const (
	negotiationFrequency = 20 * time.Millisecond

	dtlsRetransmissionInterval = 100 * time.Millisecond
	iceDisconnectedTimeout     = 10 * time.Second
	iceFailedTimeout           = 5 * time.Second
	iceKeepaliveInterval       = 2 * time.Second
)

// isIPv6 reports whether ip is an IPv6 address (i.e. not IPv4). Used to keep
// only IPv6 candidates when IPv6Only is enabled.
func isIPv6(ip net.IP) bool {
	return ip.To4() == nil
}

// PCTransport is a wrapper around PeerConnection, with some helper methods
type PCTransport struct {
	log protoLogger.Logger
	pc  *webrtc.PeerConnection

	lock                      sync.Mutex
	pendingCandidates         []webrtc.ICECandidateInit
	debouncedNegotiate        func(func())
	renegotiate               bool
	currentOfferIceCredential string
	pendingRestartIceOffer    *webrtc.SessionDescription
	restartAfterGathering     bool
	nackGenerator             *sdkinterceptor.NackGeneratorInterceptorFactory
	closed                    bool
	rttFromXR                 atomic.Bool

	onRemoteDescriptionSettled func() error
	onRTTUpdate                func(rtt uint32)

	OnOffer func(description webrtc.SessionDescription)

	// Bandwidth estimation
	estimator     cc.BandwidthEstimator
	estimatorChan chan cc.BandwidthEstimator
}

type PCTransportParams struct {
	Configuration webrtc.Configuration
	Codecs        []webrtc.RTPCodecParameters
	// RTXForCodecs pairs each video codec of Codecs with an RTX codec.
	RTXForCodecs bool
	// DefaultVideoFeedback gives video codecs of Codecs without RTCP feedback the default video feedback.
	DefaultVideoFeedback bool

	RetransmitBufferSize       uint16
	Pacer                      pacer.Factory
	Interceptors               []interceptor.Factory
	IncludeDefaultInterceptors bool
	OnRTTUpdate                func(rtt uint32)
	IsSender                   bool
	DTLSEllipticCurves         []dtlsElliptic.Curve
	IPv6Only                   bool
	// Unexported so callers cannot bypass the engine's turns: TLS wrapping.
	iceProxyDialer proxy.Dialer
}

func (t *PCTransport) registerDefaultInterceptors(params PCTransportParams, i *interceptor.Registry) error {
	if params.Pacer != nil {
		i.Add(sdkinterceptor.NewPacerInterceptorFactory(params.Pacer))
	}

	// nack interceptor
	generator := &sdkinterceptor.NackGeneratorInterceptorFactory{}
	var generatorOption []nack.ResponderOption
	if params.RetransmitBufferSize > 0 {
		generatorOption = append(generatorOption, nack.ResponderSize(params.RetransmitBufferSize))
	}
	t.nackGenerator = generator

	responder, err := nack.NewResponderInterceptor(generatorOption...)
	if err != nil {
		return err
	}
	i.Add(generator)
	i.Add(responder)

	// rtcp report interceptor
	if err := webrtc.ConfigureRTCPReports(i); err != nil {
		return err
	}

	// twcc interceptor
	twccGenerator, err := twcc.NewSenderInterceptor()
	if err != nil {
		return err
	}
	i.Add(twccGenerator)

	// twcc header extension interceptor (must be before LimitSizeInterceptor)
	twccHeaderExt, err := twcc.NewHeaderExtensionInterceptor()
	if err != nil {
		return err
	}
	i.Add(twccHeaderExt)

	i.Add(sdkinterceptor.NewLimitSizeInterceptorFactory())

	if params.OnRTTUpdate != nil {
		i.Add(sdkinterceptor.NewRTTInterceptorFactory(t.handleRTTUpdate))
	}

	var onXRRtt func(rtt uint32)
	if params.IsSender {
		// publisher only responds to XR request for sfu to measure RTT
		onXRRtt = func(rtt uint32) {}
	} else {
		onXRRtt = func(rtt uint32) {
			t.rttFromXR.Store(true)
			t.setRTT(rtt)
		}
	}
	i.Add(lkinterceptor.NewRTTFromXRFactory(onXRRtt))

	// Add GCC congestion control (only for sender transports)
	if params.IsSender {
		congestionController, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
			return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(500_000))
		})
		if err != nil {
			return err
		}

		estimatorChan := make(chan cc.BandwidthEstimator, 1)
		congestionController.OnNewPeerConnection(func(id string, estimator cc.BandwidthEstimator) {
			estimatorChan <- estimator
		})
		i.Add(congestionController)
		t.estimatorChan = estimatorChan
	}

	return nil
}

func NewPCTransport(params PCTransportParams) (*PCTransport, error) {
	m := &webrtc.MediaEngine{}
	if len(params.Codecs) > 0 {
		if err := registerCodecs(m, params.Codecs, params.RTXForCodecs, params.DefaultVideoFeedback); err != nil {
			return nil, err
		}
	} else if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	audioLevelExtension := webrtc.RTPHeaderExtensionCapability{URI: sdp.AudioLevelURI}
	if err := m.RegisterHeaderExtension(audioLevelExtension, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	sdesMidExtension := webrtc.RTPHeaderExtensionCapability{URI: sdp.SDESMidURI}
	if err := m.RegisterHeaderExtension(sdesMidExtension, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	sdesRtpStreamIdExtension := webrtc.RTPHeaderExtensionCapability{URI: sdp.SDESRTPStreamIDURI}
	if err := m.RegisterHeaderExtension(sdesRtpStreamIdExtension, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	absCaptureTimeExtension := webrtc.RTPHeaderExtensionCapability{URI: absCaptureTimeURI}
	if err := m.RegisterHeaderExtension(absCaptureTimeExtension, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	if err := m.RegisterHeaderExtension(absCaptureTimeExtension, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	i := &interceptor.Registry{}

	t := &PCTransport{
		debouncedNegotiate: debounce.New(negotiationFrequency),
		onRTTUpdate:        params.OnRTTUpdate,
	}

	if params.Interceptors != nil {
		for _, c := range params.Interceptors {
			i.Add(c)
		}
		if params.IncludeDefaultInterceptors {
			err := t.registerDefaultInterceptors(params, i)
			if err != nil {
				return nil, err
			}
		}
	} else {
		err := t.registerDefaultInterceptors(params, i)
		if err != nil {
			return nil, err
		}
	}

	m.RegisterFeedback(webrtc.RTCPFeedback{Type: "nack"}, webrtc.RTPCodecTypeVideo)
	m.RegisterFeedback(webrtc.RTCPFeedback{Type: "nack", Parameter: "pli"}, webrtc.RTPCodecTypeVideo)

	m.RegisterFeedback(webrtc.RTCPFeedback{Type: webrtc.TypeRTCPFBTransportCC}, webrtc.RTPCodecTypeVideo)
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: sdp.TransportCCURI}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	m.RegisterFeedback(webrtc.RTCPFeedback{Type: webrtc.TypeRTCPFBTransportCC}, webrtc.RTPCodecTypeAudio)
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: sdp.TransportCCURI}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}

	se := webrtc.SettingEngine{}
	se.SetSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80)
	if len(params.DTLSEllipticCurves) > 0 {
		se.SetDTLSEllipticCurves(params.DTLSEllipticCurves...)
	} else {
		se.SetDTLSEllipticCurves(defaultDTLSEllipticCurves...)
	}
	se.SetDTLSRetransmissionInterval(dtlsRetransmissionInterval)
	se.SetICETimeouts(iceDisconnectedTimeout, iceFailedTimeout, iceKeepaliveInterval)
	if params.iceProxyDialer != nil {
		se.SetICEProxyDialer(params.iceProxyDialer)
	}
	if params.IPv6Only {
		// Only gather IPv6 local candidates (so only IPv6 is sent to the server)
		// and reject any IPv4 remote candidates advertised by the server.
		se.SetIPFilter(isIPv6)
		se.SetRemoteIPFilter(isIPv6)
	}
	lf := pionlogger.NewLoggerFactory(logger)
	if lf != nil {
		se.LoggerFactory = lf
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se), webrtc.WithInterceptorRegistry(i))
	pc, err := api.NewPeerConnection(params.Configuration)
	if err != nil {
		return nil, err
	}

	t.pc = pc

	pc.OnICEGatheringStateChange(t.onICEGatheringStateChange)
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		t.log.Debugw("ICE connection state changed", "state", state)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		t.log.Debugw("peer connection state changed", "state", state)
	})

	return t, nil
}

// SetLogger overrides default logger.
func (t *PCTransport) SetLogger(l protoLogger.Logger) {
	t.log = l
}

func (t *PCTransport) handleRTTUpdate(rtt uint32) {
	t.SetRTT(rtt)

	if t.onRTTUpdate != nil {
		t.onRTTUpdate(rtt)
	}
}

func (t *PCTransport) onICEGatheringStateChange(state webrtc.ICEGatheringState) {
	if state != webrtc.ICEGatheringStateComplete {
		return
	}

	go func() {
		t.lock.Lock()
		if t.restartAfterGathering {
			t.lock.Unlock()
			t.log.Debugw("restarting ICE after ICE gathering")
			if err := t.createAndSendOffer(&webrtc.OfferOptions{ICERestart: true}); err != nil {
				t.log.Errorw("could not restart ICE", err)
			}
		} else if t.pendingRestartIceOffer != nil {
			t.log.Debugw("accept remote restart ice offer after ICE gathering")
			offer := t.pendingRestartIceOffer
			t.pendingRestartIceOffer = nil
			t.lock.Unlock()
			if err := t.SetRemoteDescription(*offer); err != nil {
				t.log.Errorw("could not accept remote restart ICE offer", err)
			}
		} else {
			t.lock.Unlock()
		}
	}()
}

func (t *PCTransport) AddICECandidate(candidate webrtc.ICECandidateInit) error {
	if t.pc.RemoteDescription() == nil {
		t.lock.Lock()
		t.pendingCandidates = append(t.pendingCandidates, candidate)
		t.lock.Unlock()
		return nil
	}

	return t.pc.AddICECandidate(candidate)
}

// registerCodecs registers an explicit codec list. With defaultVideoFeedback, a
// video codec given without RTCP feedback gets the default video feedback. With
// rtx, each video codec is paired with an RTX codec, at the next payload type,
// unless the list already has an RTX codec with exactly "apt=<payload type>" or
// that payload type is taken or out of range. Pion's sender only uses an RTX
// codec whose fmtp line is exactly "apt=<payload type>", so an RTX codec with
// more parameters, such as rtx-time, is kept but does not stop the pairing. An
// RTX codec without a payload type, as WithCodecs gives one, cannot carry
// retransmissions: with rtx, it is dropped and replaced.
func registerCodecs(m *webrtc.MediaEngine, codecs []webrtc.RTPCodecParameters, rtx, defaultVideoFeedback bool) error {
	isRTX := func(codec webrtc.RTPCodecParameters) bool {
		return strings.EqualFold(codec.MimeType, webrtc.MimeTypeRTX)
	}

	usedPayloadTypes := make(map[webrtc.PayloadType]bool, len(codecs))
	hasRTX := make(map[string]bool)
	for _, codec := range codecs {
		if isRTX(codec) && codec.PayloadType == 0 {
			continue
		}
		usedPayloadTypes[codec.PayloadType] = true
		if isRTX(codec) {
			hasRTX[strings.TrimSpace(codec.SDPFmtpLine)] = true
		}
	}

	for _, codec := range codecs {
		if rtx && isRTX(codec) && codec.PayloadType == 0 {
			continue
		}

		isVideo := strings.HasPrefix(strings.ToLower(codec.MimeType), "video/")
		isMedia := isVideo &&
			!isRTX(codec) &&
			!strings.EqualFold(codec.MimeType, webrtc.MimeTypeFlexFEC03)

		codecType := webrtc.RTPCodecTypeAudio
		if isVideo {
			codecType = webrtc.RTPCodecTypeVideo
		}
		if defaultVideoFeedback && isMedia && len(codec.RTCPFeedback) == 0 {
			codec.RTCPFeedback = defaultVideoRTCPFeedback()
		}
		if err := m.RegisterCodec(codec, codecType); err != nil {
			return err
		}

		if !rtx || !isMedia {
			continue
		}
		apt := fmt.Sprintf("apt=%d", codec.PayloadType)
		if hasRTX[apt] {
			continue
		}
		// payload types are 7 bits: no room for RTX after 127
		rtxPayloadType := codec.PayloadType + 1
		if codec.PayloadType >= 127 || usedPayloadTypes[rtxPayloadType] {
			logger.Infow("cannot add RTX for codec, next payload type is not available",
				"mimeType", codec.MimeType,
				"payloadType", codec.PayloadType,
				"rtxPayloadType", int(rtxPayloadType),
			)
			continue
		}
		rtxCodec := webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeRTX,
				ClockRate:   90000,
				SDPFmtpLine: apt,
			},
			PayloadType: rtxPayloadType,
		}
		if err := m.RegisterCodec(rtxCodec, webrtc.RTPCodecTypeVideo); err != nil {
			return err
		}
		usedPayloadTypes[rtxPayloadType] = true
	}
	return nil
}

// defaultVideoRTCPFeedback is the feedback RegisterDefaultCodecs gives video codecs.
func defaultVideoRTCPFeedback() []webrtc.RTCPFeedback {
	return []webrtc.RTCPFeedback{
		{Type: webrtc.TypeRTCPFBGoogREMB},
		{Type: webrtc.TypeRTCPFBCCM, Parameter: "fir"},
		{Type: webrtc.TypeRTCPFBNACK},
		{Type: webrtc.TypeRTCPFBNACK, Parameter: "pli"},
	}
}

func (t *PCTransport) PeerConnection() *webrtc.PeerConnection {
	return t.pc
}

func (t *PCTransport) IsConnected() bool {
	return t.pc.ICEConnectionState() == webrtc.ICEConnectionStateConnected
}

func (t *PCTransport) Close() error {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.closed = true

	return t.pc.Close()
}

func (t *PCTransport) SetRTT(rtt uint32) {
	if !t.rttFromXR.Load() {
		t.setRTT(rtt)
	}
}

func (t *PCTransport) setRTT(rtt uint32) {
	if g := t.nackGenerator; g != nil {
		g.SetRTT(rtt)
	}
}

func (t *PCTransport) SetRemoteDescription(sd webrtc.SessionDescription) error {
	t.lock.Lock()

	var (
		iceCredential   string
		offerRestartICE bool
	)
	if sd.Type == webrtc.SDPTypeOffer {
		var err error
		iceCredential, offerRestartICE, err = t.isRemoteOfferRestartICE(sd)
		if err != nil {
			t.log.Errorw("check remote offer restart ICE failed", err)
			t.lock.Unlock()
			return err
		}
	}

	if offerRestartICE && t.pc.ICEGatheringState() == webrtc.ICEGatheringStateGathering {
		t.log.Debugw("remote offer restart ice while ice gathering")
		t.pendingRestartIceOffer = &sd
		t.lock.Unlock()
		return nil
	}

	if err := t.pc.SetRemoteDescription(sd); err != nil {
		t.lock.Unlock()
		return err
	}

	if t.currentOfferIceCredential == "" || offerRestartICE {
		t.currentOfferIceCredential = iceCredential
	}

	for _, c := range t.pendingCandidates {
		if err := t.pc.AddICECandidate(c); err != nil {
			t.lock.Unlock()
			return err
		}
	}
	t.pendingCandidates = nil

	if t.renegotiate {
		t.renegotiate = false
		go t.createAndSendOffer(nil)
	}

	onRemoteDescriptionSettled := t.onRemoteDescriptionSettled
	t.lock.Unlock()

	if onRemoteDescriptionSettled != nil {
		return onRemoteDescriptionSettled()
	}
	return nil
}

func (t *PCTransport) OnRemoteDescriptionSettled(f func() error) {
	t.lock.Lock()
	t.onRemoteDescriptionSettled = f
	t.lock.Unlock()
}

func (t *PCTransport) GetSelectedCandidatePair() (*webrtc.ICECandidatePair, error) {
	sctp := t.pc.SCTP()
	if sctp == nil {
		return nil, errors.New("no SCTP")
	}

	dtlsTransport := sctp.Transport()
	if dtlsTransport == nil {
		return nil, errors.New("no DTLS transport")
	}

	iceTransport := dtlsTransport.ICETransport()
	if iceTransport == nil {
		return nil, errors.New("no ICE transport")
	}

	return iceTransport.GetSelectedCandidatePair()
}

func (t *PCTransport) isRemoteOfferRestartICE(sd webrtc.SessionDescription) (string, bool, error) {
	parsed, err := sd.Unmarshal()
	if err != nil {
		return "", false, err
	}
	user, pwd, err := lksdp.ExtractICECredential(parsed)
	if err != nil {
		return "", false, err
	}

	credential := fmt.Sprintf("%s:%s", user, pwd)
	// ice credential changed, remote offer restart ice
	restartICE := t.currentOfferIceCredential != "" && t.currentOfferIceCredential != credential
	return credential, restartICE, nil
}

func (t *PCTransport) Negotiate() {
	t.debouncedNegotiate(func() {
		t.createAndSendOffer(nil)
	})
}

func (t *PCTransport) GetLocalOffer() (webrtc.SessionDescription, error) {
	offer, err := t.pc.CreateOffer(nil)
	t.log.Debugw("get offer", "offer", offer.SDP)
	if err != nil {
		t.log.Errorw("could not get offer", err)
		return webrtc.SessionDescription{}, err
	}

	return offer, nil
}

func (t *PCTransport) SetLocalOffer(offer webrtc.SessionDescription) {
	if err := t.pc.SetLocalDescription(offer); err != nil {
		t.log.Errorw("could not set local description offer", err)
	}
}

func (t *PCTransport) createAndSendOffer(options *webrtc.OfferOptions) error {
	if t.OnOffer == nil {
		return nil
	}
	t.lock.Lock()
	defer t.lock.Unlock()

	if t.closed {
		t.log.Debugw("aborting Offer since transport is closed")
		return ErrAborted
	}

	iceRestart := options != nil && options.ICERestart
	if iceRestart {
		if t.pc.ICEGatheringState() == webrtc.ICEGatheringStateGathering {
			t.restartAfterGathering = true
			return nil
		}
		t.log.Debugw("restarting ICE")
	}
	if t.pc.SignalingState() == webrtc.SignalingStateHaveLocalOffer {
		if iceRestart {
			currentSD := t.pc.CurrentRemoteDescription()
			if currentSD != nil {
				if err := t.pc.SetRemoteDescription(*currentSD); err != nil {
					return err
				}
			}
		} else {
			t.renegotiate = true
			return nil
		}
	}

	t.log.Debugw("starting to negotiate")
	offer, err := t.pc.CreateOffer(options)
	t.log.Debugw("create offer", "offer", offer.SDP)
	if err != nil {
		if errors.Is(err, webrtc.ErrConnectionClosed) {
			// A debounced negotiation can fire after the connection is closed.
			t.log.Warnw("could not negotiate", err)
		} else {
			t.log.Errorw("could not negotiate", err)
		}
		return err
	}
	if err := t.pc.SetLocalDescription(offer); err != nil {
		t.log.Errorw("could not set local description", err)
		return err
	}
	t.restartAfterGathering = false
	t.OnOffer(offer)
	return nil
}

func (t *PCTransport) SetConfiguration(config webrtc.Configuration) error {
	return t.pc.SetConfiguration(config)
}

// GetBandwidthEstimator returns the current bandwidth estimator
func (t *PCTransport) GetBandwidthEstimator() cc.BandwidthEstimator {
	// If we already have an estimator, return it
	if t.estimator != nil {
		return t.estimator
	}

	// Otherwise, try to get it from the channel (non-blocking)
	select {
	case estimator := <-t.estimatorChan:
		t.estimator = estimator
		return estimator
	default:
		// No estimator available yet
		return nil
	}
}
