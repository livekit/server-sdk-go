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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v5"
	"golang.org/x/net/proxy"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	protoLogger "github.com/livekit/protocol/logger"
	protosignalling "github.com/livekit/server-sdk-go/v2/internal/protosignalling"

	"github.com/livekit/server-sdk-go/v2/e2ee"
	"github.com/livekit/server-sdk-go/v2/internal/datatrack"
	"github.com/livekit/server-sdk-go/v2/signalling"

	"github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	protoCodecs "github.com/livekit/server-sdk-go/v2/internal/protocodecs"

	dtlsElliptic "github.com/pion/dtls/v4/pkg/crypto/elliptic"
)

var (
	_ engineHandler = (*Room)(nil)
)

// -----------------------------------------------

type SimulateScenario int

const (
	SimulateSignalReconnect SimulateScenario = iota
	SimulateForceTCP
	SimulateForceTLS
	SimulateSpeakerUpdate
	SimulateMigration
	SimulateServerLeave
	SimulateNodeFailure
	// SimulateLeaveRequestFullReconnect asks the server to send a reconnect
	// LeaveRequest that drops the current region, exercising region failover.
	SimulateLeaveRequestFullReconnect
)

type ConnectionState string

const (
	ConnectionStateConnected          ConnectionState = "connected"
	ConnectionStateReconnecting       ConnectionState = "reconnecting"
	ConnectionStateSignalReconnecting ConnectionState = "signalReconnecting"
	ConnectionStateDisconnected       ConnectionState = "disconnected"
)

// -----------------------------------------------

const (
	SimulateSpeakerUpdateInterval = 5
)

type (
	TrackPubCallback func(track Track, pub TrackPublication, participant *RemoteParticipant)
	PubCallback      func(pub TrackPublication, participant *RemoteParticipant)
)

type ParticipantKind int

const (
	ParticipantStandard  = ParticipantKind(livekit.ParticipantInfo_STANDARD)
	ParticipantIngress   = ParticipantKind(livekit.ParticipantInfo_INGRESS)
	ParticipantEgress    = ParticipantKind(livekit.ParticipantInfo_EGRESS)
	ParticipantSIP       = ParticipantKind(livekit.ParticipantInfo_SIP)
	ParticipantAgent     = ParticipantKind(livekit.ParticipantInfo_AGENT)
	ParticipantConnector = ParticipantKind(livekit.ParticipantInfo_CONNECTOR)
)

type ConnectInfo struct {
	APIKey                string
	APISecret             string
	RoomName              string
	ParticipantName       string
	ParticipantIdentity   string
	ParticipantKind       ParticipantKind
	ParticipantMetadata   string
	ParticipantAttributes map[string]string
}

type connPubTrack struct {
	track           webrtc.TrackLocal
	simulcastTracks []*LocalTrack

	opts    *TrackPublicationOptions
	pubOpts []LocalTrackPublishOption
}

type connParams struct {
	*signalling.ConnectParams

	pubTracks []*connPubTrack

	preferredRegion *livekit.RegionInfo
}

type ConnectOption func(*connParams)

func WithConnectTimeout(timeout time.Duration) ConnectOption {
	return func(p *connParams) {
		p.ConnectTimeout = timeout
	}
}

// WithAutoSubscribe sets whether the participant should automatically subscribe to tracks.
// Default is true.
func WithAutoSubscribe(val bool) ConnectOption {
	return func(p *connParams) {
		p.AutoSubscribe = val
	}
}

// WithRetransmitBufferSize sets the retransmit buffer size to respond to NACK requests.
// Must be one of: 1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384, 32768.
func WithRetransmitBufferSize(val uint16) ConnectOption {
	return func(p *connParams) {
		p.RetransmitBufferSize = val
	}
}

// WithPacer enables the use of a pacer on this connection
// A pacer helps to smooth out video packet rate to avoid overwhelming downstream. Learn more at: https://chromium.googlesource.com/external/webrtc/+/master/modules/pacing/g3doc/index.md
func WithPacer(pacer pacer.Factory) ConnectOption {
	return func(p *connParams) {
		p.Pacer = pacer
	}
}

// WithInterceptors sets custom RTP interceptors for the connection.
func WithInterceptors(interceptors []interceptor.Factory) ConnectOption {
	return func(p *connParams) {
		p.Interceptors = interceptors
	}
}

// WithIncludeDefaultInterceptors sets whether to register default interceptors
// along with custom interceptors.
func WithIncludeDefaultInterceptors(include bool) ConnectOption {
	return func(p *connParams) {
		p.IncludeDefaultInterceptors = include
	}
}

// WithICETransportPolicy sets the ICE transport policy (UDP, Relay, etc.).
func WithICETransportPolicy(iceTransportPolicy webrtc.ICETransportPolicy) ConnectOption {
	return func(p *connParams) {
		p.ICETransportPolicy = iceTransportPolicy
	}
}

// WithDisableTURN removes TURN/TURNS URLs from the ICE server configuration
// provided by the SFU. Use this when the client is co-located with the SFU
// and does not need relay candidates.
func WithDisableTURN() ConnectOption {
	return func(p *connParams) {
		p.DisableTURN = true
	}
}

// WithIPv6Only restricts ICE negotiation to IPv6. Only IPv6 local candidates
// are gathered and sent to the server, and any IPv4 candidates advertised by
// the server are rejected before being added to the ICE agent. Note that IPv4
// TURN relay candidates can still appear; combine with WithDisableTURN for a
// strictly IPv6 path.
func WithIPv6Only() ConnectOption {
	return func(p *connParams) {
		p.IPv6Only = true
	}
}

// WithICEProxyDialer routes TCP TURN connections (turn:...?transport=tcp and
// turns:) through dialer, e.g. one built with golang.org/x/net/proxy. The SDK
// adds TLS for turns: servers, so dialer should return the plain tunnelled
// connection, and its LocalAddr must be a *net.TCPAddr. Host, srflx and UDP
// TURN candidates are not proxied; signalling uses HTTP(S)_PROXY instead.
func WithICEProxyDialer(dialer proxy.Dialer) ConnectOption {
	return func(p *connParams) {
		p.ICEProxyDialer = dialer
	}
}

// WithDisableRegionDiscovery disables automatic region discovery for LiveKit Cloud.
func WithDisableRegionDiscovery() ConnectOption {
	return func(p *connParams) {
		p.DisableRegionDiscovery = true
	}
}

// WithPreferredRegion tries region first, then the regions from region
// discovery, then the original URL. Use it when the caller knows its own region.
//
// Discovery ranks the regions by distance from region. If the list does not
// include region, the project cannot use it, and the SDK skips it. A server
// that does not support this ranking can leave out region even when the
// project can use it.
func WithPreferredRegion(region *livekit.RegionInfo) ConnectOption {
	return func(p *connParams) {
		if region == nil || region.Region == "" || region.Url == "" {
			p.preferredRegion = nil
			return
		}
		p.preferredRegion = proto.Clone(region).(*livekit.RegionInfo)
	}
}

// WithMetadata sets custom metadata for the participant.
func WithMetadata(metadata string) ConnectOption {
	return func(p *connParams) {
		p.Metadata = metadata
	}
}

// WithExtraAttributes sets additional key-value attributes for the participant.
// Empty string values will be ignored.
func WithExtraAttributes(attrs map[string]string) ConnectOption {
	return func(p *connParams) {
		if len(attrs) != 0 && p.Attributes == nil {
			p.Attributes = make(map[string]string, len(attrs))
		}
		for k, v := range attrs {
			if v == "" {
				continue
			}
			p.Attributes[k] = v
		}
	}
}

// WithCapabilities declares client capabilities to the server, such as
// livekit.ClientInfo_CAP_PACKET_TRAILER to receive packet trailers (frame
// metadata) instead of having the SFU strip them.
func WithCapabilities(caps ...livekit.ClientInfo_Capability) ConnectOption {
	return func(p *connParams) {
		p.Capabilities = append(p.Capabilities, caps...)
	}
}

// CodecsOption changes how WithCodecs registers its codecs.
type CodecsOption func(*codecsParams)

type codecsParams struct {
	rtx                  bool
	defaultVideoFeedback bool
}

// CodecsWithRTX pairs each video codec of a WithCodecs list with an RTX codec,
// as the default codec list does. The RTX codec takes the next payload type. A
// codec gets no RTX when the list already has an RTX codec for it, or when the
// next payload type is taken.
func CodecsWithRTX() CodecsOption {
	return func(p *codecsParams) {
		p.rtx = true
	}
}

// CodecsWithDefaultVideoFeedback gives each video codec of a WithCodecs list
// that has no RTCP feedback the feedback of the default codec list: goog-remb,
// ccm fir, nack and nack pli.
func CodecsWithDefaultVideoFeedback() CodecsOption {
	return func(p *codecsParams) {
		p.defaultVideoFeedback = true
	}
}

// WithCodecs replaces the default codec list with codecs, on both the publisher
// and the subscriber transport. The codecs are registered as given: unlike the
// default list, they get no RTX and no default RTCP feedback unless opts ask
// for them.
func WithCodecs(codecs []livekit.Codec, opts ...CodecsOption) ConnectOption {
	var cp codecsParams
	for _, opt := range opts {
		opt(&cp)
	}
	return func(p *connParams) {
		pCodecs := make([]webrtc.RTPCodecParameters, 0, len(codecs))
		for i := range codecs {
			pCodecs = append(pCodecs, protoCodecs.ToWebrtcCodecParameters(&codecs[i]))
		}
		p.Codecs = pCodecs
		p.RTXForCodecs = cp.rtx
		p.DefaultVideoFeedbackForCodecs = cp.defaultVideoFeedback
	}
}

// WithDTLSEllipticCurves configures the DTLS elliptic curves used for key exchange.
// Use this on FIPS 140-enabled systems to specify NIST-approved curves (e.g. P-256, P-384)
// instead of the default X25519.
func WithDTLSEllipticCurves(curves ...dtlsElliptic.Curve) ConnectOption {
	return func(p *connParams) {
		p.DTLSEllipticCurves = curves
	}
}

func WithLogger(l protoLogger.Logger) ConnectOption {
	return func(p *connParams) {
		p.Logger = l
	}
}

// WithDataEncryption enables end-to-end encryption for data channel messages.
// When set, outgoing data packets are encrypted and incoming EncryptedPacket
// messages are decrypted automatically using the provided KeyProvider.
func WithDataEncryption(opts *EncryptionOptions) ConnectOption {
	return func(p *connParams) {
		if opts != nil {
			p.DataEncryptionKeyProvider = opts.KeyProvider
		}
	}
}

// WithSinglePeerConnection enables single peer connection mode. In this mode
// the publisher PC handles both publishing and receiving media.
func WithSinglePeerConnection() ConnectOption {
	return func(p *connParams) {
		p.UseSinglePeerConnection = true
	}
}

// WithTrack queues a track to be published as part of the join
// request. Requires WithSinglePeerConnection(). It can be called multiple times to
// publish multiple tracks.
//
// The track's LocalTrackPublication is available via the OnLocalTrackPublished
// callback or LocalParticipant.TrackPublications() as soon as Join returns.
func WithTrack(track webrtc.TrackLocal, opts *TrackPublicationOptions, pubOpts ...LocalTrackPublishOption) ConnectOption {
	return func(p *connParams) {
		p.pubTracks = append(p.pubTracks, &connPubTrack{
			track:   track,
			opts:    opts,
			pubOpts: pubOpts,
		})
	}
}

// WithSimulcastTrack queues a simulcast video track (multiple
// LocalTracks representing different quality layers, low to high) to be
// published as part of the join request. Requires WithSinglePeerConnection().
//
// The track's LocalTrackPublication is available via the OnLocalTrackPublished
// callback or LocalParticipant.TrackPublications() as soon as Join returns.
func WithSimulcastTrack(tracks []*LocalTrack, opts *TrackPublicationOptions, pubOpts ...LocalTrackPublishOption) ConnectOption {
	return func(p *connParams) {
		p.pubTracks = append(p.pubTracks, &connPubTrack{
			simulcastTracks: tracks,
			opts:            opts,
			pubOpts:         pubOpts,
		})
	}
}

type PLIWriter func(webrtc.SSRC)

type trackPublicationWithJoin struct {
	pub *LocalTrackPublication
	// cid keys the trackPublished listener. For a single-layer publication
	// it's the track's CID; for a simulcast publication it's the main
	// (highest-quality) layer's CID, matching AddTrackRequest.Cid.
	cid       string
	opts      *TrackPublicationOptions
	pubChan   chan *livekit.TrackPublishedResponse
	simulcast bool
}

type Room struct {
	log                     protoLogger.Logger
	useSinglePeerConnection bool
	engine                  *RTCEngine
	sid                     string
	name                    string
	LocalParticipant        *LocalParticipant
	remoteDataTracks        *datatrack.RemoteManager
	callback                *RoomCallback
	sidReady                chan struct{}
	disconnectReason        livekit.DisconnectReason

	remoteParticipants map[livekit.ParticipantIdentity]*RemoteParticipant
	sidToIdentity      map[livekit.ParticipantID]livekit.ParticipantIdentity
	sidDefers          map[livekit.ParticipantID]map[livekit.TrackID]func(p *RemoteParticipant)
	// replacedSIDs rejects stale updates until DISCONNECTED or expiry.
	// Timers and the map are guarded by lock.
	replacedSIDs map[livekit.ParticipantID]*time.Timer
	// participantEvents queues each identity's participant and data track callbacks, which run
	// in order on one goroutine per identity, while other identities' run concurrently. An
	// identity has an entry while its goroutine is running. Guarded by eventsLock.
	participantEvents map[livekit.ParticipantIdentity][]func()
	// eventsClosed is set, and eventsDone closed, once the room disconnects; participant
	// callbacks are dropped from then on. Guarded by eventsLock.
	eventsClosed bool
	eventsDone   chan struct{}
	eventsLock   sync.Mutex
	// updateLock is held for writing while a participant update is applied and its callbacks
	// queued, and for reading while a media track checks its participant and publication and
	// queues its place, so a track whose publication it sees lands after the publish.
	updateLock        sync.RWMutex
	metadata          string
	activeRecording   bool
	activeSpeakers    []Participant
	serverInfo        *livekit.ServerInfo
	regionURLProvider *regionURLProvider

	sifTrailer []byte

	byteStreamHandlers *sync.Map
	byteStreamReaders  *sync.Map
	textStreamHandlers *sync.Map
	textStreamReaders  *sync.Map
	rpcHandlers        *sync.Map

	lock sync.RWMutex
}

// NewRoom can be used to update callbacks before calling Join
func NewRoom(callback *RoomCallback) *Room {
	r := &Room{
		log:                logger,
		remoteParticipants: make(map[livekit.ParticipantIdentity]*RemoteParticipant),
		sidToIdentity:      make(map[livekit.ParticipantID]livekit.ParticipantIdentity),
		sidDefers:          make(map[livekit.ParticipantID]map[livekit.TrackID]func(*RemoteParticipant)),
		replacedSIDs:       make(map[livekit.ParticipantID]*time.Timer),
		participantEvents:  make(map[livekit.ParticipantIdentity][]func()),
		eventsDone:         make(chan struct{}),
		callback:           NewRoomCallback(),
		sidReady:           make(chan struct{}),
		regionURLProvider:  newRegionURLProvider(),
		byteStreamHandlers: &sync.Map{},
		byteStreamReaders:  &sync.Map{},
		textStreamHandlers: &sync.Map{},
		textStreamReaders:  &sync.Map{},
		rpcHandlers:        &sync.Map{},
	}
	r.callback.Merge(callback)

	r.engine = NewRTCEngine(r.useSinglePeerConnection, r, r.getLocalParticipantSID, r.regionURLProvider)
	r.LocalParticipant = newLocalParticipant(r.engine, r.callback, r.serverInfo, r.log)
	r.remoteDataTracks = datatrack.NewRemoteManager(datatrack.RemoteManagerParams{Transport: &remoteDataTrackTransport{room: r}, Decryptor: r.engine.dataTrackDecryptor, Logger: r.log})
	return r
}

// ConnectToRoom creates and joins the room
func ConnectToRoom(url string, info ConnectInfo, callback *RoomCallback, opts ...ConnectOption) (*Room, error) {
	room := NewRoom(callback)
	err := room.Join(url, info, opts...)
	if err != nil {
		return nil, err
	}
	return room, nil
}

// ConnectToRoomWithToken creates and joins the room
func ConnectToRoomWithToken(url, token string, callback *RoomCallback, opts ...ConnectOption) (*Room, error) {
	room := NewRoom(callback)
	err := room.JoinWithToken(url, token, opts...)
	if err != nil {
		return nil, err
	}
	return room, nil
}

// SetLogger overrides default logger.
func (r *Room) SetLogger(l protoLogger.Logger) {
	r.log = l
	r.engine.SetLogger(l)
	r.LocalParticipant.SetLogger(l)
	r.remoteDataTracks.SetLogger(l)
	r.lock.RLock()
	for _, rp := range r.remoteParticipants {
		rp.SetLogger(l)
	}
	r.lock.RUnlock()
}

func (r *Room) Name() string {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.name
}

// SID returns the unique session ID of the room.
// This will block until session ID is available, which could take up to 2s after joining the room.
func (r *Room) SID() string {
	<-r.sidReady
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.sid
}

// PrepareConnection - with LiveKit Cloud, determine the best edge data center for the current client to connect to.
// Pass the same WithPreferredRegion option as to the join: the join reads a
// separate region list for each preferred region.
func (r *Room) PrepareConnection(url, token string, opts ...ConnectOption) error {
	cloudHostname, _ := parseCloudURL(url)
	if cloudHostname == "" {
		return nil
	}
	params := &connParams{ConnectParams: &signalling.ConnectParams{}}
	for _, opt := range opts {
		opt(params)
	}

	return r.regionURLProvider.RefreshRegionSettings(cloudHostname, token, params.preferredRegion.GetRegion())
}

// Join - joins the room with default permissions
func (r *Room) Join(url string, info ConnectInfo, opts ...ConnectOption) error {
	return r.JoinWithContext(context.Background(), url, info, opts...)
}

// JoinWithContext - like Join, but accepts a context for cancellation/deadline.
func (r *Room) JoinWithContext(ctx context.Context, url string, info ConnectInfo, opts ...ConnectOption) error {
	// generate token
	at := auth.NewAccessToken(info.APIKey, info.APISecret)
	grant := &auth.VideoGrant{
		RoomJoin: true,
		Room:     info.RoomName,
	}
	at.SetVideoGrant(grant).
		SetIdentity(info.ParticipantIdentity).
		SetMetadata(info.ParticipantMetadata).
		SetAttributes(info.ParticipantAttributes).
		SetName(info.ParticipantName).
		SetKind(livekit.ParticipantInfo_Kind(info.ParticipantKind))

	token, err := at.ToJWT()
	if err != nil {
		return err
	}

	return r.JoinWithContextAndToken(ctx, url, token, opts...)
}

// JoinWithToken - customize participant options by generating your own token
func (r *Room) JoinWithToken(url, token string, opts ...ConnectOption) error {
	return r.JoinWithContextAndToken(context.Background(), url, token, opts...)
}

// JoinWithContextAndToken - like JoinWithToken, but accepts a context for cancellation/deadline.
func (r *Room) JoinWithContextAndToken(ctx context.Context, url, token string, opts ...ConnectOption) error {
	params := &connParams{
		ConnectParams: &signalling.ConnectParams{
			AutoSubscribe:           true,
			ConnectTimeout:          5 * time.Second,
			UseSinglePeerConnection: r.useSinglePeerConnection,
		},
	}

	for _, opt := range opts {
		opt(params)
	}

	r.engine.setIncomingRequestParams(ctx, url, token, params.ConnectParams, params.DisableRegionDiscovery, params.preferredRegion)

	if params.Logger != nil {
		r.SetLogger(params.Logger)
	}

	// Enable data channel E2EE if a key provider was supplied.
	if params.DataEncryptionKeyProvider != nil {
		r.engine.dataCryptor = e2ee.NewDataCryptor(params.DataEncryptionKeyProvider)
	}

	if params.UseSinglePeerConnection {
		r.useSinglePeerConnection = params.UseSinglePeerConnection
	}
	r.engine.configureSignalling(r.useSinglePeerConnection)

	if len(params.pubTracks) > 0 && !r.useSinglePeerConnection {
		return ErrPublishRequiresSinglePC
	}

	var trackPubs []*trackPublicationWithJoin
	pubFunc := func() ([]*livekit.AddTrackRequest, error) {
		pubs, req, err := r.publishTracksWithJoin(params.pubTracks)
		trackPubs = pubs
		return req, err
	}
	cleanPubReg := func() {
		for _, tp := range trackPubs {
			r.engine.UnregisterTrackPublishedListener(tp.cid)
			// clean simulcast track transceiver as it has been set during publishing
			for _, lt := range tp.pub.simulcastTracks {
				lt.SetTransceiver(nil)
			}
		}
		trackPubs = nil
	}

	if err := r.engine.join(pubFunc, cleanPubReg); err != nil {
		return err
	}

	if err := r.completePublishWithJoin(ctx, trackPubs); err != nil {
		return err
	}

	return nil
}

// Disconnect leaves the room, indicating the client initiated the disconnect.
func (r *Room) Disconnect() {
	r.DisconnectWithReason(livekit.DisconnectReason_CLIENT_INITIATED)
}

// DisconnectWithReason leaves the room with a specific disconnect reason.
func (r *Room) DisconnectWithReason(reason livekit.DisconnectReason) {
	_ = r.engine.SendLeaveWithReason(reason)
	r.cleanup()
}

// ConnectionState returns the current connection state of the room.
func (r *Room) ConnectionState() ConnectionState {
	r.lock.RLock()
	defer r.lock.RUnlock()

	switch r.engine.currentState() {
	case connectionManagerStateInitial, connectionManagerStateClosed:
		return ConnectionStateDisconnected
	case connectionManagerStateResuming:
		return ConnectionStateSignalReconnecting
	case connectionManagerStateReconnecting:
		return ConnectionStateReconnecting
	case connectionManagerStateConnected:
		return ConnectionStateConnected
	}

	return ConnectionStateDisconnected
}

func (r *Room) deferParticipantUpdate(sid livekit.ParticipantID, trackID livekit.TrackID, fnc func(p *RemoteParticipant)) {
	r.lock.Lock()
	defer r.lock.Unlock()

	if r.sidDefers[sid] == nil {
		r.sidDefers[sid] = make(map[livekit.TrackID]func(p *RemoteParticipant))
	}
	r.sidDefers[sid][trackID] = fnc
}

func (r *Room) runParticipantDefers(sid livekit.ParticipantID, p *RemoteParticipant) {
	fncs := r.takeParticipantDefers(sid)
	if len(fncs) == 0 {
		return
	}
	r.logDeferredUpdates(sid, p, len(fncs))
	for _, fnc := range fncs {
		fnc(p)
	}
}

// takeParticipantDefers removes the participant's deferred updates and returns them.
func (r *Room) takeParticipantDefers(sid livekit.ParticipantID) map[livekit.TrackID]func(p *RemoteParticipant) {
	r.lock.Lock()
	defer r.lock.Unlock()
	fncs := r.sidDefers[sid]
	delete(r.sidDefers, sid)
	return fncs
}

func (r *Room) logDeferredUpdates(sid livekit.ParticipantID, p *RemoteParticipant, n int) {
	r.log.Infow(
		"running deferred updates for participant",
		"participant", p.Identity(),
		"participantID", sid,
		"numUpdates", n,
	)
}

func (r *Room) clearParticipantDefers(sid livekit.ParticipantID, pi *livekit.ParticipantInfo) {
	r.lock.Lock()
	defer r.lock.Unlock()

	for trackID := range r.sidDefers[sid] {
		found := false
		for _, ti := range pi.Tracks {
			if livekit.TrackID(ti.GetSid()) == trackID {
				found = true
				break
			}
		}
		if !found {
			r.log.Infow(
				"deleting deferred update for participant",
				"participant", pi.Identity,
				"participantID", sid,
				"trackID", trackID,
			)
			delete(r.sidDefers[sid], trackID)
			if len(r.sidDefers[sid]) == 0 {
				delete(r.sidDefers, sid)
			}
		}
	}
}

// GetParticipantByIdentity returns a remote participant by their identity.
// Returns nil if not found.
// Note: this represents the current view from the local participant's perspective
func (r *Room) GetParticipantByIdentity(identity string) *RemoteParticipant {
	r.lock.RLock()
	defer r.lock.RUnlock()

	return r.remoteParticipants[livekit.ParticipantIdentity(identity)]
}

// GetParticipantBySID returns a remote participant by their session ID.
// Returns nil if not found.
// Note: this represents the current view from the local participant's perspective
func (r *Room) GetParticipantBySID(sid string) *RemoteParticipant {
	r.lock.RLock()
	defer r.lock.RUnlock()

	if identity, ok := r.sidToIdentity[livekit.ParticipantID(sid)]; ok {
		return r.remoteParticipants[identity]
	}
	return nil
}

// GetRemoteParticipants returns all remote participants in the room as seen by the local participant
// Note: this does not represent the exact state from the server's view. To get all participants that
// exists on the server, use [RoomServiceClient.ListParticipants] instead.
func (r *Room) GetRemoteParticipants() []*RemoteParticipant {
	r.lock.RLock()
	defer r.lock.RUnlock()

	var participants []*RemoteParticipant
	for _, rp := range r.remoteParticipants {
		participants = append(participants, rp)
	}
	return participants
}

// ActiveSpeakers returns a list of currently active speakers.
// Speakers are ordered by audio level (loudest first).
func (r *Room) ActiveSpeakers() []Participant {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.activeSpeakers
}

func (r *Room) Metadata() string {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.metadata
}

// IsRecording returns true if the room is currently being recorded.
func (r *Room) IsRecording() bool {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.activeRecording
}

// ServerInfo returns information about the LiveKit server.
func (r *Room) ServerInfo() *livekit.ServerInfo {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return proto.Clone(r.serverInfo).(*livekit.ServerInfo)
}

// SifTrailer returns the SIF (Server Injected Frames) trailer data used by E2EE
func (r *Room) SifTrailer() []byte {
	r.lock.RLock()
	defer r.lock.RUnlock()
	trailer := make([]byte, len(r.sifTrailer))
	copy(trailer, r.sifTrailer)
	return trailer
}

func (r *Room) addRemoteParticipant(pi *livekit.ParticipantInfo, updateExisting bool) *RemoteParticipant {
	rp, events := r.addRemoteParticipantEvents(pi, updateExisting, false)
	runEvents(events)
	// nothing is queued for a participant added outside an update
	rp.markStarted()
	return rp
}

// addRemoteParticipantEvents adds or updates the participant and returns the callbacks that report
// its metadata, attributes and tracks, for the caller to run.
func (r *Room) addRemoteParticipantEvents(pi *livekit.ParticipantInfo, updateExisting, notifyConnect bool) (*RemoteParticipant, []func()) {
	r.lock.Lock()
	defer r.lock.Unlock()
	rp, ok := r.remoteParticipants[livekit.ParticipantIdentity(pi.Identity)]
	if ok {
		var events []func()
		if updateExisting {
			events = rp.updateInfoEvents(pi)
			r.sidToIdentity[livekit.ParticipantID(pi.Sid)] = livekit.ParticipantIdentity(pi.Identity)
		}

		return rp, events
	}

	rp, events := newRemoteParticipant(pi, r, func(ssrc webrtc.SSRC) {
		pli := []rtcp.Packet{
			&rtcp.PictureLossIndication{SenderSSRC: uint32(ssrc), MediaSSRC: uint32(ssrc)},
		}
		if subscriber, ok := r.engine.Subscriber(); ok {
			_ = subscriber.pc.WriteRTCP(pli)
		}
	}, r.log.WithValues("participant", pi.Identity))
	// Publish the completion channel with the participant. Participants in
	// the join snapshot have no connect handler to wait for.
	if notifyConnect {
		rp.connectDone = make(chan struct{})
		rp.tracksReady = make(chan struct{})
		if len(pi.DataTracks) != 0 {
			rp.initialDataDone = make(chan struct{})
			rp.initialDataTracks = make(map[livekit.TrackID]bool, len(pi.DataTracks))
			for _, info := range pi.DataTracks {
				rp.initialDataTracks[livekit.TrackID(info.GetSid())] = true
			}
		}
	}
	r.remoteParticipants[livekit.ParticipantIdentity(pi.Identity)] = rp
	r.sidToIdentity[livekit.ParticipantID(pi.Sid)] = livekit.ParticipantIdentity(pi.Identity)
	return rp, events
}

func (r *Room) sendSyncState() {
	var previousOffer *webrtc.SessionDescription
	var previousAnswer *webrtc.SessionDescription
	if r.useSinglePeerConnection {
		publisher, ok := r.engine.Publisher()
		if ok {
			previousOffer = publisher.pc.RemoteDescription()
			previousAnswer = publisher.pc.LocalDescription()
		}
	} else {
		subscriber, ok := r.engine.Subscriber()
		if ok {
			previousOffer = subscriber.pc.RemoteDescription()
			previousAnswer = subscriber.pc.LocalDescription()
		}
	}
	if previousOffer == nil || previousAnswer == nil {
		return
	}

	var trackSids []string
	var trackSidsDisabled []string
	sendUnsub := r.engine.getConnectParams().AutoSubscribe
	for _, rp := range r.GetRemoteParticipants() {
		for _, t := range rp.TrackPublications() {
			if t.IsSubscribed() != sendUnsub {
				trackSids = append(trackSids, t.SID())
			}

			if rpub, ok := t.(*RemoteTrackPublication); ok {
				if !rpub.IsEnabled() {
					trackSidsDisabled = append(trackSidsDisabled, t.SID())
				}
			}
		}
	}

	var publishedTracks []*livekit.TrackPublishedResponse
	for _, t := range r.LocalParticipant.TrackPublications() {
		if t.Track() != nil {
			publishedTracks = append(publishedTracks, &livekit.TrackPublishedResponse{
				Cid:   t.Track().ID(),
				Track: t.TrackInfo(),
			})
		}
	}

	var dataChannels []*livekit.DataChannelInfo
	getDCinfo := func(dc *webrtc.DataChannel, target livekit.SignalTarget) {
		if dc != nil && dc.ID() != nil {
			dataChannels = append(dataChannels, &livekit.DataChannelInfo{
				Label:  dc.Label(),
				Id:     uint32(*dc.ID()),
				Target: target,
			})
		}
	}

	getDCinfo(r.engine.GetDataChannel(livekit.DataPacket_RELIABLE), livekit.SignalTarget_PUBLISHER)
	getDCinfo(r.engine.GetDataChannel(livekit.DataPacket_LOSSY), livekit.SignalTarget_PUBLISHER)
	getDCinfo(r.engine.GetDataChannelSub(livekit.DataPacket_RELIABLE), livekit.SignalTarget_SUBSCRIBER)
	getDCinfo(r.engine.GetDataChannelSub(livekit.DataPacket_LOSSY), livekit.SignalTarget_SUBSCRIBER)

	r.engine.SendSyncState(&livekit.SyncState{
		Offer:  protosignalling.ToProtoSessionDescription(*previousOffer, 0, nil),
		Answer: protosignalling.ToProtoSessionDescription(*previousAnswer, 0, nil),
		Subscription: &livekit.UpdateSubscription{
			TrackSids: trackSids,
			Subscribe: !sendUnsub,
		},
		PublishTracks:     publishedTracks,
		PublishDataTracks: r.LocalParticipant.dataTracks.PublishResponsesForSyncState(),
		DataChannels:      dataChannels,
		TrackSidsDisabled: trackSidsDisabled,
		// MIGRATION-TODO DatachannelReceiveStates
	})
}

func (r *Room) cleanup() {
	r.closeParticipantEvents()
	r.lock.Lock()
	for _, timer := range r.replacedSIDs {
		timer.Stop()
	}
	clear(r.replacedSIDs)
	r.lock.Unlock()
	r.engine.Close()
	r.LocalParticipant.closeTracks()
	r.LocalParticipant.dataTracks.Shutdown()
	r.remoteDataTracks.Shutdown()
	r.setSid("", true)

	r.byteStreamHandlers.Clear()
	r.byteStreamReaders.Range(func(key, value any) bool {
		if reader, ok := value.(*ByteStreamReader); ok {
			reader.close()
		}
		return true
	})
	r.byteStreamReaders.Clear()

	r.textStreamHandlers.Clear()
	r.textStreamReaders.Range(func(key, value any) bool {
		if reader, ok := value.(*TextStreamReader); ok {
			reader.close()
		}
		return true
	})
	r.textStreamReaders.Clear()

	r.rpcHandlers.Clear()
	r.LocalParticipant.cleanup()
}

func (r *Room) setSid(sid string, allowEmpty bool) {
	r.lock.Lock()
	if sid != "" || allowEmpty {
		select {
		case <-r.sidReady:
		// already closed
		default:
			r.sid = sid
			close(r.sidReady)
		}
	}
	r.lock.Unlock()
}

// Simulate triggers various test scenarios for debugging and testing purposes.
// This is primarily used for development and testing.
func (r *Room) Simulate(scenario SimulateScenario) {
	r.engine.Simulate(scenario)
}

func (r *Room) getLocalParticipantSID() string {
	if r.LocalParticipant != nil {
		return r.LocalParticipant.SID()
	}

	return ""
}

func (r *Room) publishTracksWithJoin(pubTracks []*connPubTrack) ([]*trackPublicationWithJoin, []*livekit.AddTrackRequest, error) {
	addTrackRequests := make([]*livekit.AddTrackRequest, 0, len(pubTracks))
	trackPubs := make([]*trackPublicationWithJoin, 0, len(pubTracks))

	rollback := func() {
		for _, tp := range trackPubs {
			r.engine.UnregisterTrackPublishedListener(tp.cid)
			for _, lt := range tp.pub.simulcastTracks {
				lt.SetTransceiver(nil)
			}
		}
	}

	for _, pubTrack := range pubTracks {
		var (
			publication *LocalTrackPublication
			req         *livekit.AddTrackRequest
			simulcast   bool
			err         error
		)
		switch {
		case len(pubTrack.simulcastTracks) > 0:
			publication, req, _, err = r.LocalParticipant.prepareSimulcastTrackPublication(pubTrack.simulcastTracks, pubTrack.opts, pubTrack.pubOpts...)
			simulcast = true
		case pubTrack.track != nil:
			publication, req, err = r.LocalParticipant.prepareTrackPublication(pubTrack.track, pubTrack.opts, pubTrack.pubOpts...)
		default:
			err = ErrInvalidParameter
		}
		if err != nil {
			r.log.Errorw("failed to prepare publish track with join", err)
			// Roll back listeners and transceivers we already registered so the
			// publisher PC doesn't ship orphan m-sections in the join offer.
			rollback()
			return nil, nil, err
		}
		pubChan := make(chan *livekit.TrackPublishedResponse, 1)
		r.engine.RegisterTrackPublishedListener(req.Cid, pubChan)
		trackPubs = append(trackPubs, &trackPublicationWithJoin{
			pub:       publication,
			cid:       req.Cid,
			opts:      pubTrack.opts,
			pubChan:   pubChan,
			simulcast: simulcast,
		})
		addTrackRequests = append(addTrackRequests, req)
	}

	return trackPubs, addTrackRequests, nil
}

func (r *Room) completePublishWithJoin(ctx context.Context, trackPubs []*trackPublicationWithJoin) error {
	if len(trackPubs) == 0 {
		return nil
	}

	g, gctx := errgroup.WithContext(ctx)
	waitCtx, cancel := context.WithTimeout(gctx, trackPublishTimeout)
	defer cancel()
	for _, tp := range trackPubs {
		publication, cid, opts, pubChan, simulcast := tp.pub, tp.cid, tp.opts, tp.pubChan, tp.simulcast
		g.Go(func() error {
			defer r.engine.UnregisterTrackPublishedListener(cid)

			var pubRes *livekit.TrackPublishedResponse
			select {
			case pubRes = <-pubChan:
			case <-waitCtx.Done():
				return waitCtx.Err()
			}

			publication.updateInfo(pubRes.Track)
			r.LocalParticipant.addPublication(publication)
			r.LocalParticipant.notifyTrackPublished(publication)
			label := "published track"
			if simulcast {
				label = "published simulcast track"
			}
			r.engine.log.Infow(label, "name", opts.Name, "source", opts.Source.String(), "trackID", pubRes.Track.Sid)
			return nil
		})
	}

	return g.Wait()
}

// RegisterRpcCtxMethod establishes the participant as a receiver for calls of the specified RPC method.
// Will overwrite any existing callback for the same method.
//
//   - @param method - The name of the indicated RPC method
//   - @param handler - Will be invoked when an RPC request for this method is received
//   - @returns A promise that resolves when the method is successfully registered
//
// Example:
//
//	room.LocalParticipant?.registerRpcMethod(
//		"greet",
//		func (data: RpcInvocationData) => {
//			fmt.Println("Received greeting from ", data.callerIdentity, "with payload ", data.payload)
//			return "Hello, " + data.callerIdentity + "!";
//		}
//	);
//
// The handler should return either a string or an error.
// If unable to respond within `responseTimeout`, the request will result in an error on the caller's side.
//
// You may throw errors of type `RpcError` with a string `message` in the handler,
// and they will be received on the caller's side with the message intact.
// Other errors thrown in your handler will not be transmitted as-is, and will instead arrive to the caller as `1500` ("Application Error").
func (r *Room) RegisterRpcCtxMethod(method string, handler RpcHandlerCtxFunc) error {
	if _, loaded := r.rpcHandlers.LoadOrStore(method, handler); loaded {
		return fmt.Errorf("rpc handler already registered for method: %s, unregisterRpcMethod before trying to register again", method)
	}
	return nil
}

func (r *Room) RegisterRpcMethod(method string, handler RpcHandlerFunc) error {
	return r.RegisterRpcCtxMethod(method, func(ctx context.Context, data []byte) ([]byte, error) {
		req := RpcInvocationData{Payload: string(data)}
		if deadline, ok := ctx.Deadline(); ok && !deadline.IsZero() {
			req.ResponseTimeout = time.Until(deadline)
		}
		if meta := RPCMetadataFromContext(ctx); meta != nil {
			req.RequestID = meta.RequestID
			req.CallerIdentity = meta.CallerIdentity
			req.ResponseTimeout = meta.ResponseTimeout
		}
		resp, err := handler(req)
		return []byte(resp), err
	})
}

// UnregisterRpcMethod unregisters a previously registered RPC method.
func (r *Room) UnregisterRpcMethod(method string) {
	r.rpcHandlers.Delete(method)
}

// RegisterTextStreamHandler registers a handler for incoming text streams on a specific topic.
// The handler will be called when a text stream is received for the given topic.
// It returns an error if a handler is already registered for this topic.
func (r *Room) RegisterTextStreamHandler(topic string, handler TextStreamHandler) error {
	if _, loaded := r.textStreamHandlers.LoadOrStore(topic, handler); loaded {
		return fmt.Errorf("text stream handler already registered for topic: %s", topic)
	}
	return nil
}

// UnregisterTextStreamHandler removes a previously registered text stream handler.
func (r *Room) UnregisterTextStreamHandler(topic string) {
	r.textStreamHandlers.Delete(topic)
}

// RegisterByteStreamHandler registers a handler for incoming byte streams on a specific topic.
// The handler will be called when a byte stream is received for the given topic.
// It returns an error if a handler is already registered for this topic.
func (r *Room) RegisterByteStreamHandler(topic string, handler ByteStreamHandler) error {
	if _, loaded := r.byteStreamHandlers.LoadOrStore(topic, handler); loaded {
		return fmt.Errorf("byte stream handler already registered for topic: %s", topic)
	}
	return nil
}

// UnregisterByteStreamHandler removes a previously registered byte stream handler.
func (r *Room) UnregisterByteStreamHandler(topic string) {
	r.byteStreamHandlers.Delete(topic)
}

// engineHandler implementation
func (r *Room) OnMediaTrack(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	// ensure we have the participant
	participantID, streamID := unpackStreamID(track.StreamID())
	trackID := track.ID()

	if strings.HasPrefix(streamID, "TR_") {
		// backwards compatibility
		trackID = streamID
	}
	r.onMediaTrack(livekit.ParticipantID(participantID), livekit.TrackID(trackID), func(p *RemoteParticipant) {
		p.addSubscribedMediaTrack(track, trackID, receiver)
	})
}

// onMediaTrack applies a subscribed media track with update, which reports it, or defers it until
// its participant is known. It first waits for the participant's callbacks queued so far, so the
// track is reported subscribed after it's reported published, giving a short connect handler
// time to install its callbacks. A track whose publication hasn't arrived yet first waits
// for it (waitPublication), then for the callbacks queued up to its publish. The subscribed
// callbacks run on the caller's goroutine, one pion starts for each track, so they never hold up
// the participant's queue. Callbacks about an earlier participant object under the same identity
// or SID are always waited for (waitStarted); the wait for this object's own is bounded
// (subscribedQueueWait), and past it, the track is reported ahead of them. A participant that left, or that a full reconnect
// replaced, while the track waited gets nothing, as does any track once the room has
// disconnected, and a track unpublished by the time its wait is over.
func (r *Room) onMediaTrack(participantID livekit.ParticipantID, trackID livekit.TrackID, update func(p *RemoteParticipant)) {
	// under updateLock, an update's state and its callbacks' place in the queue are seen together
	r.updateLock.RLock()
	rp := r.GetParticipantBySID(string(participantID))
	if rp == nil {
		r.log.Infow(
			"could not find participant, deferring track update",
			"participantID", participantID,
			"trackID", trackID,
		)
		r.deferParticipantUpdate(participantID, trackID, update)
		r.updateLock.RUnlock()
		return
	}
	var reached <-chan struct{}
	if rp.getPublication(string(trackID)) != nil {
		reached = r.queueParticipantMark(rp.Identity())
	}
	r.updateLock.RUnlock()
	if reached == nil {
		if reached = r.waitPublication(rp, participantID, trackID); reached == nil {
			return
		}
	}
	if !r.waitStarted(rp) || !r.waitParticipantMark(reached, rp, trackID) || r.closed() ||
		r.GetParticipantBySID(string(participantID)) != rp || rp.getPublication(string(trackID)) == nil {
		return
	}
	update(rp)
	r.runParticipantDefers(participantID, rp)
}

// publicationWait is how long a media track that arrives before its publication waits for it.
const publicationWait = 5 * time.Second

// waitPublication waits for the publication of a media track that arrived before it, then queues
// the track's mark, after the publish, and returns it. It returns nil if the participant leaves,
// the publication comes and goes between two polls, or the room disconnects, first. If the publication doesn't arrive in time, it queues
// OnTrackSubscriptionFailed and returns nil.
func (r *Room) waitPublication(rp *RemoteParticipant, participantID livekit.ParticipantID, trackID livekit.TrackID) <-chan struct{} {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.Now().Add(publicationWait)
	for {
		select {
		case <-r.eventsDone:
			return nil
		case <-ticker.C:
		}
		r.updateLock.RLock()
		var reached <-chan struct{}
		switch {
		case r.GetParticipantBySID(string(participantID)) != rp:
			// it left, which the app has been told of
		case rp.getPublication(string(trackID)) != nil:
			reached = r.queueParticipantMark(rp.Identity())
		case rp.wasUnpublished(string(trackID)):
			// published and unpublished between two polls, which the app has been told of; a
			// track unpublished before it's reported subscribed is reported neither way
		case time.Now().After(deadline):
			sid := string(trackID)
			r.queueParticipantEvents(rp.Identity(), func() {
				rp.Callback.OnTrackSubscriptionFailed(sid, rp)
				rp.roomCallback.OnTrackSubscriptionFailed(sid, rp)
			})
		default:
			r.updateLock.RUnlock()
			continue
		}
		r.updateLock.RUnlock()
		return reached
	}
}

// queueParticipantMark queues a mark after the callbacks queued so far for the identity, and
// returns a channel that's closed once the queue reaches it.
func (r *Room) queueParticipantMark(identity string) <-chan struct{} {
	reached := make(chan struct{})
	r.queueParticipantEvents(identity, func() { close(reached) })
	return reached
}

// waitStarted waits, unbounded, for the queue to reach the participant object rp: for the
// callbacks about an earlier object under its identity or SID, which a rejoin or a full reconnect
// replaced, to run. A track of rp waits for them so an app keyed by identity or SID hears the old
// object's unsubscribes and disconnect before the new subscribe. It reports false if the room
// disconnects first. The bound on a track's wait (subscribedQueueWait) covers only rp's own
// callbacks, which are the ones that can wait for the track.
func (r *Room) waitStarted(rp *RemoteParticipant) bool {
	select {
	case <-rp.started:
		return true
	case <-r.eventsDone:
		return false
	}
}

// closed reports whether the room has disconnected, after which no participant callback runs.
func (r *Room) closed() bool {
	select {
	case <-r.eventsDone:
		return true
	default:
		return false
	}
}

// subscribedQueueWait bounds how long a subscribed media track waits, once the queue has reached
// its participant object (waitStarted), for that object's queued callbacks. A callback that waits for a later event about its own participant, such as
// OnTrackPublished waiting for OnTrackSubscribed, would otherwise hold
// the track, and so itself, forever. Past it, the track is reported subscribed while the
// callbacks are still running, out of order, rather than not at all.
const subscribedQueueWait = time.Second

// A media subscription waits for both its queued mark and any connect
// setup, sharing the existing media budget. Neither wait stalls updates.
func (r *Room) waitParticipantMark(reached <-chan struct{}, rp *RemoteParticipant, trackID livekit.TrackID) bool {
	timer := time.NewTimer(subscribedQueueWait)
	defer timer.Stop()
	for _, done := range []<-chan struct{}{reached, rp.tracksReady} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-r.eventsDone:
			return false
		case <-timer.C:
			r.log.Warnw(
				"participant callbacks still running, reporting track subscribed ahead of them", nil,
				"participant", rp.Identity(), "trackID", trackID, "waited", subscribedQueueWait,
			)
			return true
		}
	}
	return true
}

func (r *Room) OnRoomJoined(
	room *livekit.Room,
	participant *livekit.ParticipantInfo,
	otherParticipants []*livekit.ParticipantInfo,
	serverInfo *livekit.ServerInfo,
	sifTrailer []byte,
) {
	r.lock.Lock()
	r.name = room.Name
	r.metadata = room.Metadata
	r.activeRecording = room.ActiveRecording
	r.serverInfo = serverInfo
	r.sifTrailer = make([]byte, len(sifTrailer))
	copy(r.sifTrailer, sifTrailer)
	r.lock.Unlock()

	r.setSid(room.Sid, false)

	r.LocalParticipant.updateInfo(participant)
	r.LocalParticipant.updateSubscriptionPermission()

	for _, pi := range otherParticipants {
		r.addRemoteParticipant(pi, true)
		r.clearParticipantDefers(livekit.ParticipantID(pi.Sid), pi)
		// no need to run participant defers here, since we are connected for the first time
	}
	r.remoteDataTracks.HandleParticipantUpdate(otherParticipants, r.LocalParticipant.Identity())
}

func (r *Room) OnDisconnected(reason livekit.DisconnectReason) {
	r.closeParticipantEvents()
	r.lock.Lock()
	r.disconnectReason = reason
	r.lock.Unlock()

	r.callback.OnDisconnected()
	r.callback.OnDisconnectedWithReason(GetDisconnectionReason(reason))

	r.cleanup()
}

// DisconnectReason returns the raw protocol disconnect reason reported by the
// server. Returns livekit.DisconnectReason_UNKNOWN_REASON if the room has not
// been disconnected or no reason was reported. Use this when the coarse
// DisconnectionReason enum surfaced by OnDisconnectedWithReason collapses
// values you need to distinguish (e.g. ROOM_DELETED vs ROOM_CLOSED).
func (r *Room) DisconnectReason() livekit.DisconnectReason {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.disconnectReason
}

func (r *Room) OnRestarting() {
	r.callback.OnReconnecting()

	for _, rp := range r.GetRemoteParticipants() {
		r.OnParticipantDisconnect(rp, livekit.DisconnectReason_UNKNOWN_REASON)
	}
}

func (r *Room) OnRestarted(
	room *livekit.Room,
	participant *livekit.ParticipantInfo,
	otherParticipants []*livekit.ParticipantInfo,
) {
	r.OnRoomUpdate(room)

	r.LocalParticipant.updateInfo(participant)
	r.LocalParticipant.updateSubscriptionPermission()

	r.OnParticipantUpdate(otherParticipants)

	r.LocalParticipant.republishTracks()
	r.LocalParticipant.dataTracks.RepublishTracks()
	r.remoteDataTracks.HandleParticipantSnapshot(otherParticipants, r.LocalParticipant.Identity())
	r.remoteDataTracks.ResendSubscriptionUpdates()
}

func (r *Room) OnRestartConnected() {
	r.callback.OnReconnected()
}

func (r *Room) OnResuming() {
	r.callback.OnSignalReconnecting()
}

func (r *Room) OnResumed() {
	r.callback.OnReconnected()
	r.sendSyncState()
	r.LocalParticipant.updateSubscriptionPermission()
}

func (r *Room) OnDataPacket(identity string, dataPacket DataPacket) {
	if identity == r.LocalParticipant.Identity() {
		// if sent by itself, do not handle data
		return
	}
	p := r.GetParticipantByIdentity(identity)
	params := DataReceiveParams{
		SenderIdentity: identity,
		Sender:         p,
	}
	switch msg := dataPacket.(type) {
	case *UserDataPacket: // compatibility
		params.Topic = msg.Topic
		if p != nil {
			p.Callback.OnDataReceived(msg.Payload, params)
		}
		r.callback.OnDataReceived(msg.Payload, params)
	}
	if p != nil {
		p.Callback.OnDataPacket(dataPacket, params)
	}
	r.callback.OnDataPacket(dataPacket, params)
}

func (r *Room) OnParticipantUpdate(participants []*livekit.ParticipantInfo) {
	applied := make([]*livekit.ParticipantInfo, 0, len(participants))
	// the local participant's callbacks run inline, so outside updateLock
	local := make([]bool, len(participants))
	for i, pi := range participants {
		if pi.Sid == r.LocalParticipant.SID() || pi.Identity == r.LocalParticipant.Identity() {
			local[i] = true
			r.LocalParticipant.updateInfo(pi)
		}
	}
	var events []participantEvent
	r.updateLock.Lock()
	for i, pi := range participants {
		if local[i] {
			applied = append(applied, pi)
			continue
		}

		if r.takeReplacedSID(pi) {
			// a participant replaced by a rejoin under its identity; its updates are stale
			continue
		}
		rp := r.GetParticipantByIdentity(pi.Identity)
		if rp != nil && rp.SID() != pi.Sid {
			if pi.State == livekit.ParticipantInfo_DISCONNECTED || joinedBefore(joinedAtMs(pi), rp.joinedAtMs()) {
				// an earlier connection under this identity; the current one stays
				continue
			}
			// the identity rejoined as a new participant
			r.rememberReplacedSID(livekit.ParticipantID(rp.SID()))
			events = append(events, eventsFor(rp.Identity(), r.removeParticipant(rp, livekit.DisconnectReason_DUPLICATE_IDENTITY))...)
			rp = nil
		}
		applied = append(applied, pi)
		isNew := rp == nil

		if pi.State == livekit.ParticipantInfo_DISCONNECTED {
			if rp != nil {
				events = append(events, eventsFor(rp.Identity(), r.removeParticipant(rp, pi.GetDisconnectReason()))...)
			}
		} else if isNew {
			var initial []func()
			rp, initial = r.addRemoteParticipantEvents(pi, true, true)
			r.clearParticipantDefers(livekit.ParticipantID(pi.Sid), pi)
			connected := rp
			// its initial metadata, attributes and tracks are reported just before its connect, as
			// when they ran inline, and after a rejoin's disconnect for the old participant; the
			// mark before them is where callbacks about this participant object start
			events = append(events, participantEvent{pi.Identity, connected.markStarted})
			events = append(events, eventsFor(pi.Identity, initial)...)
			events = append(events, participantEvent{pi.Identity, func() { r.reportParticipantConnected(connected) }})
			events = append(events, r.deferredTrackEvent(pi, rp)...)
		} else {
			changes := rp.updateInfoEvents(pi)
			r.clearParticipantDefers(livekit.ParticipantID(pi.Sid), pi)
			events = append(events, eventsFor(pi.Identity, changes)...)
			events = append(events, r.deferredTrackEvent(pi, rp)...)
		}
	}
	for _, event := range events {
		r.queueParticipantEvents(event.identity, event.run)
	}
	r.updateLock.Unlock()
	// data track callbacks are queued under their publisher's identity, after these
	r.remoteDataTracks.HandleParticipantUpdate(applied, r.LocalParticipant.Identity())
}

// Give a short connect handler time to install track callbacks. A handler
// may itself wait for an initial data track or a media subscription, so only
// disconnect and replacement wait for the handler to finish unconditionally.
const trackSetupWait = 50 * time.Millisecond

// Launch connect in queue order. Wait only for the handoff: the handler
// itself may be waiting for the very next update on this queue.
func (r *Room) reportParticipantConnected(rp *RemoteParticipant) {
	started := make(chan struct{})
	go func() {
		releaseTracks := func() { r.releaseParticipantTracks(rp) }
		timer := time.AfterFunc(trackSetupWait, releaseTracks)
		defer func() {
			close(rp.connectDone)
			if timer.Stop() {
				releaseTracks()
			}
		}()
		if r.closed() {
			close(started)
			return
		}
		close(started)
		r.callback.OnParticipantConnected(rp)
	}()
	<-started
}

// A later callback on the identity queue may itself be waiting for connect.
// Release deferred announcements here, off that queue. The connect handler
// and the setup timer arrange for exactly one of them to call this.
func (r *Room) releaseParticipantTracks(rp *RemoteParticipant) {
	if rp.initialDataDone == nil {
		close(rp.tracksReady)
		return
	}
	r.eventsLock.Lock()
	close(rp.tracksReady)
	pending := rp.pendingData
	rp.pendingData = nil
	r.eventsLock.Unlock()

	defer close(rp.initialDataDone)
	for _, run := range pending {
		if r.closed() {
			return
		}
		run()
	}
}

// The join's data publications follow connect, including tracks carried
// over to a new SID. Keep their ordered backlog off the update path.
func (r *Room) queueDataTrackEvent(identity string, sid livekit.TrackID, publisher *RemoteParticipant, run func()) {
	current := r.GetParticipantByIdentity(identity)
	r.queueParticipantEvents(identity, func() {
		if current != nil && current.initialDataDone != nil {
			// Append under the same lock that transfers the backlog at setup.
			// New tracks can still arrive during setup. Once setup ends, no
			// data event can overtake the deferred publications or removals.
			r.eventsLock.Lock()
			select {
			case <-current.tracksReady:
				r.eventsLock.Unlock()
				select {
				case <-current.initialDataDone:
				case <-r.eventsDone:
					return
				}
			default:
				deferEvent := publisher != current || current.initialDataTracks[sid]
				if deferEvent {
					current.pendingData = append(current.pendingData, run)
				}
				r.eventsLock.Unlock()
				if deferEvent {
					return
				}
			}
		}
		if !r.closed() {
			run()
		}
	})
}

// deferredTrackEvent takes the participant's deferred track subscriptions and returns an event
// that marks where they belong in its queue: after this update's callbacks, its connect and the
// tracks' publishes among them. Each track is then reported as onMediaTrack reports one, on a
// goroutine of its own since a subscribed callback may block for the track's life, once the queue
// reaches the mark. Each track's publication exists now, so one that's gone by then was
// unpublished, or its participant left, before the app was told of the subscription; it's
// dropped, as is every track once the room has disconnected.
func (r *Room) deferredTrackEvent(pi *livekit.ParticipantInfo, rp *RemoteParticipant) []participantEvent {
	sid := livekit.ParticipantID(pi.Sid)
	fncs := r.takeParticipantDefers(sid)
	if len(fncs) == 0 {
		return nil
	}
	r.logDeferredUpdates(sid, rp, len(fncs))
	reached := make(chan struct{})
	for trackID, fnc := range fncs {
		go func() {
			if !r.waitStarted(rp) || !r.waitParticipantMark(reached, rp, trackID) || r.closed() ||
				r.GetParticipantBySID(pi.Sid) != rp || rp.getPublication(string(trackID)) == nil {
				return
			}
			fnc(rp)
		}()
	}
	return []participantEvent{{pi.Identity, func() { close(reached) }}}
}

// An old DISCONNECTED may be lost across a signal interruption. Keep a
// minute of protection for updates without distinct join times. Earlier
// timestamps are still rejected independently after the timer expires.
func (r *Room) rememberReplacedSID(sid livekit.ParticipantID) {
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.closed() {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Minute, func() {
		r.lock.Lock()
		defer r.lock.Unlock()
		if r.replacedSIDs[sid] == timer {
			delete(r.replacedSIDs, sid)
		}
	})
	r.replacedSIDs[sid] = timer
}

// takeReplacedSID reports whether pi comes from a participant replaced by a rejoin, and forgets
// the SID once its DISCONNECTED update arrives.
func (r *Room) takeReplacedSID(pi *livekit.ParticipantInfo) bool {
	sid := livekit.ParticipantID(pi.Sid)
	r.lock.Lock()
	defer r.lock.Unlock()
	timer, replaced := r.replacedSIDs[sid]
	if !replaced {
		return false
	}
	if pi.State == livekit.ParticipantInfo_DISCONNECTED {
		timer.Stop()
		delete(r.replacedSIDs, sid)
	}
	return true
}

// joinedBefore reports whether join time a is strictly before b, both in milliseconds. A zero
// time is unknown and never before another.
func joinedBefore(a, b int64) bool {
	return a != 0 && b != 0 && a < b
}

func joinedAtMs(pi *livekit.ParticipantInfo) int64 {
	if pi.JoinedAtMs != 0 {
		return pi.JoinedAtMs
	}
	return pi.JoinedAt * 1000
}

func (r *Room) OnParticipantDisconnect(rp *RemoteParticipant, reason livekit.DisconnectReason) {
	if rp == nil {
		return
	}
	r.updateLock.Lock()
	defer r.updateLock.Unlock()
	r.queueParticipantEvents(rp.Identity(), r.removeParticipant(rp, reason)...)
}

// participantEvent is a callback about the participant with the given identity.
type participantEvent struct {
	identity string
	run      func()
}

// eventsFor returns each callback as its own event, so once the room disconnects, those not yet
// run are dropped.
func eventsFor(identity string, callbacks []func()) []participantEvent {
	events := make([]participantEvent, 0, len(callbacks))
	for _, run := range callbacks {
		events = append(events, participantEvent{identity, run})
	}
	return events
}

// queueParticipantEvents runs callbacks about the participant with this identity after those
// already queued for it, off the caller's goroutine. So a rejoin's disconnect for the old
// participant comes before the connect for the new one, and a data track it carried over is
// reported after both. Each identity's callbacks run on their own goroutine, so a callback that
// blocks holds up only its own identity's. Once the room disconnects, they're dropped.
func (r *Room) queueParticipantEvents(identity string, events ...func()) {
	if len(events) == 0 {
		return
	}
	id := livekit.ParticipantIdentity(identity)
	r.eventsLock.Lock()
	if r.eventsClosed {
		r.eventsLock.Unlock()
		return
	}
	queue, running := r.participantEvents[id]
	r.participantEvents[id] = append(queue, events...)
	r.eventsLock.Unlock()
	if !running {
		go r.drainParticipantEvents(id)
	}
}

func (r *Room) drainParticipantEvents(id livekit.ParticipantIdentity) {
	for {
		r.eventsLock.Lock()
		queue := r.participantEvents[id]
		if len(queue) == 0 {
			delete(r.participantEvents, id)
			r.eventsLock.Unlock()
			return
		}
		event := queue[0]
		queue[0] = nil
		r.participantEvents[id] = queue[1:]
		r.eventsLock.Unlock()
		event()
	}
}

// closeParticipantEvents drops the participant callbacks still queued, and any queued later, as
// the room disconnects. A callback already running finishes; each identity's goroutine then finds
// its queue empty and exits.
func (r *Room) closeParticipantEvents() {
	r.eventsLock.Lock()
	defer r.eventsLock.Unlock()
	if r.eventsClosed {
		return
	}
	r.eventsClosed = true
	for id, queue := range r.participantEvents {
		clear(queue)
		r.participantEvents[id] = queue[:0]
	}
	close(r.eventsDone)
}

// removeParticipant removes rp from the room and returns the callbacks that report its subscribed
// tracks unsubscribed and then report it.
func (r *Room) removeParticipant(rp *RemoteParticipant, reason livekit.DisconnectReason) []func() {
	r.lock.Lock()
	if r.remoteParticipants[livekit.ParticipantIdentity(rp.Identity())] != rp {
		r.lock.Unlock()
		return nil // a duplicate leave or an old object from before a rejoin
	}
	delete(r.remoteParticipants, livekit.ParticipantIdentity(rp.Identity()))
	delete(r.sidToIdentity, livekit.ParticipantID(rp.SID()))
	delete(r.sidDefers, livekit.ParticipantID(rp.SID()))
	if i := slices.Index(r.activeSpeakers, Participant(rp)); i >= 0 {
		// Previously returned speaker snapshots may still be in use.
		r.activeSpeakers = slices.Delete(slices.Clone(r.activeSpeakers), i, i+1)
		go r.callback.OnActiveSpeakersChanged(r.activeSpeakers)
	}
	r.lock.Unlock()

	unsubscribed := rp.unpublishAllTracks()
	r.LocalParticipant.handleParticipantDisconnected(rp.Identity())

	rp.lock.Lock()
	rp.info.DisconnectReason = reason
	rp.lock.Unlock()
	return append(unsubscribed, func() {
		for _, done := range []<-chan struct{}{rp.connectDone, rp.initialDataDone} {
			if done == nil {
				continue
			}
			select {
			case <-done:
			case <-r.eventsDone:
				return
			}
		}
		if !r.closed() {
			r.callback.OnParticipantDisconnected(rp)
		}
	})
}

func (r *Room) OnSpeakersChanged(speakerUpdates []*livekit.SpeakerInfo) {
	speakerMap := make(map[string]Participant)
	for _, p := range r.ActiveSpeakers() {
		speakerMap[p.SID()] = p
	}
	for _, info := range speakerUpdates {
		var participant Participant
		if info.Sid == r.LocalParticipant.SID() {
			participant = r.LocalParticipant
		} else {
			rp := r.GetParticipantBySID(info.Sid)
			if rp == nil {
				continue
			}
			participant = rp
		}

		participant.setAudioLevel(info.Level)
		participant.setIsSpeaking(info.Active)

		if info.Active {
			speakerMap[info.Sid] = participant
		} else {
			delete(speakerMap, info.Sid)
		}
	}

	activeSpeakers := slices.SortedFunc(maps.Values(speakerMap), func(p1, p2 Participant) int {
		return cmp.Compare(p2.AudioLevel(), p1.AudioLevel())
	})
	r.lock.Lock()
	// A participant may have left or been replaced while its speaking
	// callback ran. Do not put the old object back in the speaker list.
	activeSpeakers = slices.DeleteFunc(activeSpeakers, func(p Participant) bool {
		rp, remote := p.(*RemoteParticipant)
		return remote && r.remoteParticipants[livekit.ParticipantIdentity(rp.Identity())] != rp
	})
	r.activeSpeakers = activeSpeakers
	r.lock.Unlock()
	go r.callback.OnActiveSpeakersChanged(activeSpeakers)
}

func (r *Room) OnConnectionQuality(updates []*livekit.ConnectionQualityInfo) {
	for _, update := range updates {
		if update.ParticipantSid == r.LocalParticipant.SID() {
			r.LocalParticipant.setConnectionQualityInfo(update)
		} else {
			p := r.GetParticipantBySID(update.ParticipantSid)
			if p != nil {
				p.setConnectionQualityInfo(update)
			} else {
				r.log.Debugw("could not find participant", "sid", update.ParticipantSid,
					"localParticipant", r.LocalParticipant.SID())
			}
		}
	}
}

func (r *Room) OnRoomUpdate(room *livekit.Room) {
	metadataChanged := false
	recordingChanged := false
	r.lock.Lock()
	if r.metadata != room.Metadata {
		metadataChanged = true
		r.metadata = room.Metadata
	}
	if r.activeRecording != room.ActiveRecording {
		recordingChanged = true
		r.activeRecording = room.ActiveRecording
	}
	r.lock.Unlock()
	r.setSid(room.Sid, false)
	if metadataChanged {
		go r.callback.OnRoomMetadataChanged(room.Metadata)
	}
	if recordingChanged {
		go r.callback.OnRecordingStatusChanged(room.ActiveRecording)
	}
}

func (r *Room) OnRoomMoved(moved *livekit.RoomMovedResponse) {
	r.log.Infow("room moved", "newRoom", moved.Room.Name)
	r.OnRoomUpdate(moved.Room)

	// setSid is one-shot; update name/sid directly so the getters report the destination room.
	r.lock.Lock()
	r.name = moved.Room.Name
	r.sid = moved.Room.Sid
	r.lock.Unlock()

	for _, rp := range r.GetRemoteParticipants() {
		r.OnParticipantDisconnect(rp, livekit.DisconnectReason_MIGRATION)
	}

	go r.callback.OnRoomMoved(moved.Room.Name, moved.Token)
	go r.callback.OnRoomMovedWithSID(moved.Room.Name, moved.Room.Sid, moved.Token)

	infos := make([]*livekit.ParticipantInfo, 0, len(moved.OtherParticipants)+1)
	infos = append(infos, moved.Participant)
	infos = append(infos, moved.OtherParticipants...)
	r.OnParticipantUpdate(infos)
	r.remoteDataTracks.HandleParticipantSnapshot(moved.OtherParticipants, r.LocalParticipant.Identity())
}

func (r *Room) OnTrackRemoteMuted(msg *livekit.MuteTrackRequest) {
	for _, pub := range r.LocalParticipant.TrackPublications() {
		if pub.SID() == msg.Sid {
			localPub := pub.(*LocalTrackPublication)
			// TODO: pause sending data because it'll be dropped by SFU
			localPub.setMuted(msg.Muted, true)
		}
	}
}

func (r *Room) OnSubscriptionPermissionUpdate(update *livekit.SubscriptionPermissionUpdate) {
	rp := r.GetParticipantBySID(update.ParticipantSid)
	if rp == nil {
		r.log.Debugw("could not find participant", "sid", update.ParticipantSid)
		return
	}
	pub := rp.getPublication(update.TrackSid)
	if pub == nil {
		r.log.Debugw("could not find track", "participant", rp.Identity(), "trackID", update.TrackSid)
		return
	}
	if pub.setAllowed(update.Allowed) {
		rp.Callback.OnTrackSubscriptionPermissionChanged(pub, update.Allowed, rp)
		rp.roomCallback.OnTrackSubscriptionPermissionChanged(pub, update.Allowed, rp)
	}
}

func (r *Room) OnLocalTrackUnpublished(msg *livekit.TrackUnpublishedResponse) {
	err := r.LocalParticipant.UnpublishTrack(msg.TrackSid)
	if err != nil {
		r.log.Errorw("could not unpublish track", err, "trackID", msg.TrackSid)
	}
}

func (r *Room) OnTranscription(transcription *livekit.Transcription) {
	var (
		p           Participant
		publication TrackPublication
	)

	if transcription.TranscribedParticipantIdentity == r.LocalParticipant.Identity() {
		p = r.LocalParticipant
		publication = r.LocalParticipant.getPublication(transcription.TrackId)
	} else {
		rp := r.GetParticipantByIdentity(transcription.TranscribedParticipantIdentity)
		if rp == nil {
			r.log.Debugw("received transcription for unknown participant", "participant", transcription.TranscribedParticipantIdentity)
			return
		}
		publication = rp.getPublication(transcription.TrackId)
		p = rp
	}
	transcriptionSegments := ExtractTranscriptionSegments(transcription)

	r.callback.OnTranscriptionReceived(transcriptionSegments, p, publication)
}

func (r *Room) OnLocalTrackSubscribed(trackSubscribed *livekit.TrackSubscribed) {
	trackPublication := r.LocalParticipant.getLocalPublication(trackSubscribed.TrackSid)
	if trackPublication == nil {
		r.log.Debugw("received track subscribed for unknown track", "trackID", trackSubscribed.TrackSid)
		return
	}
	r.callback.OnLocalTrackSubscribed(trackPublication, r.LocalParticipant)
}

func (r *Room) OnSubscribedQualityUpdate(subscribedQualityUpdate *livekit.SubscribedQualityUpdate) {
	r.LocalParticipant.handleSubscribedQualityUpdate(subscribedQualityUpdate)
}

func (r *Room) OnSubscribedAudioCodecUpdate(subscribedAudioCodecUpdate *livekit.SubscribedAudioCodecUpdate) {
	r.LocalParticipant.handleSubscribedAudioCodecUpdate(subscribedAudioCodecUpdate)
}

func (r *Room) OnMediaSectionsRequirement(mediaSectionsRequirement *livekit.MediaSectionsRequirement) {
	addTransceivers := func(transport *PCTransport, kind webrtc.RTPCodecType, count uint32) {
		for i := uint32(0); i < count; i++ {
			if _, err := transport.PeerConnection().AddTransceiverFromKind(
				kind,
				webrtc.RTPTransceiverInit{
					Direction: webrtc.RTPTransceiverDirectionRecvonly,
				},
			); err != nil {
				r.log.Warnw(
					"could not add transceiver", err,
					"room", r.name,
					"roomID", r.sid,
					"participant", r.LocalParticipant.Identity(),
					"participantID", r.LocalParticipant.SID(),
					"kind", kind,
				)
			} else {
				r.log.Debugw(
					"added transceiver of kind",
					"room", r.name,
					"roomID", r.sid,
					"participant", r.LocalParticipant.Identity(),
					"participantID", r.LocalParticipant.SID(),
					"kind", kind,
				)
			}
		}
	}

	publisher, ok := r.engine.Publisher()
	if !ok {
		r.log.Warnw("no publisher peer connection", ErrNoPeerConnection)
		return
	}

	addTransceivers(publisher, webrtc.RTPCodecTypeAudio, mediaSectionsRequirement.NumAudios)
	addTransceivers(publisher, webrtc.RTPCodecTypeVideo, mediaSectionsRequirement.NumVideos)
	publisher.Negotiate()
}

// OnRequestResponse handles responses to signal requests that no caller is waiting on.
func (r *Room) OnRequestResponse(res *livekit.RequestResponse) {
	if r.LocalParticipant.dataTracks.HandleRequestResponse(res) {
		return
	}
	if res.GetReason() != livekit.RequestResponse_OK {
		r.log.Warnw(
			"signal request failed", nil,
			"requestID", res.GetRequestId(),
			"reason", res.GetReason(),
			"message", res.GetMessage(),
		)
	}
}

func (r *Room) OnPublishDataTrackResponse(publishDataTrackResponse *livekit.PublishDataTrackResponse) {
	r.LocalParticipant.dataTracks.HandlePublishResponse(publishDataTrackResponse)
}

func (r *Room) OnUnpublishDataTrackResponse(unpublishDataTrackResponse *livekit.UnpublishDataTrackResponse) {
	r.LocalParticipant.dataTracks.HandleUnpublishResponse(unpublishDataTrackResponse)
}

func (r *Room) OnDataTrackSubscriberHandles(dataTrackSubscriberHandles *livekit.DataTrackSubscriberHandles) {
	r.remoteDataTracks.HandleSubscriberHandles(dataTrackSubscriberHandles)
}

func (r *Room) OnDataTrackPacket(data []byte) {
	r.remoteDataTracks.HandlePacket(data)
}

func (r *Room) OnStreamHeader(streamHeader *livekit.DataStream_Header, participantIdentity string) {
	switch header := streamHeader.ContentHeader.(type) {
	case *livekit.DataStream_Header_TextHeader:
		streamHandlerCallback, ok := r.textStreamHandlers.Load(streamHeader.Topic)
		if !ok {
			r.log.Debugw("ignoring incoming text stream due to no handler for topic", "topic", streamHeader.Topic)
			return
		}

		info := TextStreamInfo{
			baseStreamInfo: &baseStreamInfo{
				Id:         streamHeader.StreamId,
				MimeType:   streamHeader.MimeType,
				Size:       streamHeader.TotalLength,
				Topic:      streamHeader.Topic,
				Timestamp:  streamHeader.Timestamp,
				Attributes: streamHeader.Attributes,
			},
		}

		textStreamReader := NewTextStreamReader(info, streamHeader.TotalLength)
		r.textStreamReaders.Store(streamHeader.StreamId, textStreamReader)
		go streamHandlerCallback.(TextStreamHandler)(textStreamReader, participantIdentity)
	case *livekit.DataStream_Header_ByteHeader:
		streamHandlerCallback, ok := r.byteStreamHandlers.Load(streamHeader.Topic)
		if !ok {
			r.log.Debugw("ignoring incoming byte stream due to no handler for topic", "topic", streamHeader.Topic)
			return
		}

		info := ByteStreamInfo{
			baseStreamInfo: &baseStreamInfo{
				Id:         streamHeader.StreamId,
				MimeType:   streamHeader.MimeType,
				Size:       streamHeader.TotalLength,
				Topic:      streamHeader.Topic,
				Timestamp:  streamHeader.Timestamp,
				Attributes: streamHeader.Attributes,
			},
			Name: &header.ByteHeader.Name,
		}

		byteStreamReader := NewByteStreamReader(info, streamHeader.TotalLength)
		r.byteStreamReaders.Store(streamHeader.StreamId, byteStreamReader)
		go streamHandlerCallback.(ByteStreamHandler)(byteStreamReader, participantIdentity)
	}
}

func (r *Room) OnStreamChunk(streamChunk *livekit.DataStream_Chunk) {
	streamId := streamChunk.StreamId

	byteStreamReader, ok := r.byteStreamReaders.Load(streamId)
	if ok {
		if len(streamChunk.Content) > 0 {
			byteStreamReader.(*ByteStreamReader).enqueue(streamChunk)
		}
	}

	textStreamReader, ok := r.textStreamReaders.Load(streamId)
	if ok {
		if len(streamChunk.Content) > 0 {
			textStreamReader.(*TextStreamReader).enqueue(streamChunk)
		}
	}
}

func (r *Room) OnStreamTrailer(streamTrailer *livekit.DataStream_Trailer) {
	streamId := streamTrailer.StreamId

	byteStreamReader, ok := r.byteStreamReaders.Load(streamId)
	if ok {
		reader := byteStreamReader.(*ByteStreamReader)
		for k, v := range streamTrailer.Attributes {
			reader.Info.Attributes[k] = v
		}
		reader.close()
		r.byteStreamReaders.Delete(streamId)
	}

	textStreamReader, ok := r.textStreamReaders.Load(streamId)
	if ok {
		reader := textStreamReader.(*TextStreamReader)
		for k, v := range streamTrailer.Attributes {
			reader.Info.Attributes[k] = v
		}
		reader.close()
		r.textStreamReaders.Delete(streamId)
	}
}

func (r *Room) OnRpcRequest(callerIdentity, requestId, method, payload string, responseTimeout time.Duration, version uint32) {
	r.engine.publishRpcAck(callerIdentity, requestId)
	returnError := func(e *RpcError) {
		r.engine.publishRpcResponse(callerIdentity, requestId, nil, e)
	}

	if version != 1 {
		returnError(rpcErrorFromBuiltInCodes(RpcUnsupportedVersion, nil))
		return
	}

	handler, ok := r.rpcHandlers.Load(method)
	if !ok {
		returnError(rpcErrorFromBuiltInCodes(RpcUnsupportedMethod, nil))
		return
	}
	ctx := context.Background()
	ctx = withRPCMetadata(ctx, &RpcInvocationMetadata{
		RequestID:       requestId,
		CallerIdentity:  callerIdentity,
		ResponseTimeout: responseTimeout,
	})
	var cancel func()
	if responseTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, responseTimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	response, err := handler.(RpcHandlerCtxFunc)(ctx, []byte(payload))

	if err != nil {
		if e, ok := errors.AsType[*RpcError](err); ok {
			returnError(e)
			return
		}
		r.log.Warnw("unexpected error returned by RPC handler for method, using application error instead", err, "method", method)
		returnError(rpcErrorFromBuiltInCodes(RpcApplicationError, nil))
		return
	}

	if len(response) > MaxDataBytes {
		returnError(rpcErrorFromBuiltInCodes(RpcResponsePayloadTooLarge, nil))
		return
	}
	r.engine.publishRpcResponse(callerIdentity, requestId, response, nil)
}

func (r *Room) OnRpcAck(requestId string) {
	r.LocalParticipant.HandleIncomingRpcAck(requestId)
}

func (r *Room) OnRpcResponse(requestId string, payload *string, error *RpcError) {
	r.LocalParticipant.HandleIncomingRpcResponse(requestId, payload, error)
}

// ---------------------------------------------------------

func unpackStreamID(packed string) (participantId string, trackId string) {
	parts := strings.Split(packed, "|")
	if len(parts) > 1 {
		return parts[0], packed[len(parts[0])+1:]
	}
	return packed, ""
}
