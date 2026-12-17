package lksdk

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/server-sdk-go/v2/signalling"
)

func TestFilterTURNServers(t *testing.T) {
	tests := []struct {
		name     string
		input    []*livekit.ICEServer
		expected []*livekit.ICEServer
	}{
		{
			name: "removes turn and turns URLs, keeps stun",
			input: []*livekit.ICEServer{
				{
					Urls: []string{
						"turn:ip-10-0-0-1.host.livekit.cloud:3478?transport=udp",
						"turns:oashburn1b.turn.livekit.cloud:443?transport=tcp",
						"stun:stun.l.google.com:19302",
					},
					Username:   "user",
					Credential: "pass",
				},
			},
			expected: []*livekit.ICEServer{
				{
					Urls:       []string{"stun:stun.l.google.com:19302"},
					Username:   "user",
					Credential: "pass",
				},
			},
		},
		{
			name: "case insensitive",
			input: []*livekit.ICEServer{
				{
					Urls:       []string{"TURN:host:3478", "TURNS:host:443", "STUN:host:3478"},
					Username:   "user",
					Credential: "pass",
				},
			},
			expected: []*livekit.ICEServer{
				{
					Urls:       []string{"STUN:host:3478"},
					Username:   "user",
					Credential: "pass",
				},
			},
		},
		{
			name: "drops server entirely when all URLs are turn",
			input: []*livekit.ICEServer{
				{
					Urls: []string{
						"turn:host:3478",
						"turns:host:443?transport=tcp",
					},
					Username:   "user",
					Credential: "pass",
				},
			},
			expected: nil,
		},
		{
			name:     "nil input",
			input:    nil,
			expected: nil,
		},
		{
			name: "multiple servers",
			input: []*livekit.ICEServer{
				{
					Urls:       []string{"turn:host:3478"},
					Username:   "user1",
					Credential: "pass1",
				},
				{
					Urls:       []string{"stun:stun.l.google.com:19302"},
					Username:   "",
					Credential: "",
				},
			},
			expected: []*livekit.ICEServer{
				{
					Urls:       []string{"stun:stun.l.google.com:19302"},
					Username:   "",
					Credential: "",
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := filterTURNServers(tc.input)
			require.Equal(t, tc.expected, result)
		})
	}
}

func TestWithICEServersCopiesInput(t *testing.T) {
	servers := []*livekit.ICEServer{{
		Urls: []string{"turn:relay.example.com"}, Username: "user", Credential: "original",
	}}
	opt := WithICEServers(servers)
	servers[0].Credential = "changed"
	servers[0].Urls[0] = "turn:changed.example.com"
	servers[0] = nil

	params := &connParams{ConnectParams: &signalling.ConnectParams{}}
	opt(params)
	require.Len(t, params.ICEServers, 1)
	require.NotNil(t, params.ICEServers[0])
	require.Equal(t, "original", params.ICEServers[0].Credential)
	require.Equal(t, []string{"turn:relay.example.com"}, params.ICEServers[0].Urls)
}

func TestJoinRejectsNilICEServer(t *testing.T) {
	room := NewRoom(nil)
	t.Cleanup(room.Disconnect)
	err := room.JoinWithToken("", "", WithICEServers([]*livekit.ICEServer{
		{Urls: []string{"stun:relay.example.com"}}, nil,
	}))
	require.ErrorIs(t, err, ErrInvalidParameter)
}

func TestFailedRoomJoinStopsDataTrackSender(t *testing.T) {
	room := NewRoom(nil)
	t.Cleanup(room.engine.Close)
	done := room.engine.dataTrackSender.done
	err := room.JoinWithToken("", "", WithICEServers([]*livekit.ICEServer{nil}))
	require.ErrorIs(t, err, ErrInvalidParameter)
	select {
	case <-done:
		t.Fatal("direct Join closed a caller-owned room")
	default:
	}

	joined, err := finishRoomJoin(room, err)
	require.Nil(t, joined)
	require.ErrorIs(t, err, ErrInvalidParameter)
	select {
	case <-done:
	default:
		t.Fatal("connection helper left the data track sender running")
	}
}

func TestMakeRTCConfigurationICEServers(t *testing.T) {
	sfu := []*livekit.ICEServer{{Urls: []string{"stun:stun.l.google.com:19302"}}}
	extra := []*livekit.ICEServer{{
		Urls:       []string{"turn:turn.example.com:3478?transport=udp", "turns:turn.example.com:443?transport=tcp"},
		Username:   "user",
		Credential: "pass",
	}}
	engine := func(params signalling.ConnectParams) *RTCEngine {
		return &RTCEngine{connectionManager: &connectionManager{
			incomingRequestParams: connectionRequestParams{connectParams: params},
		}}
	}

	t.Run("appends to the SFU servers", func(t *testing.T) {
		config, _ := engine(signalling.ConnectParams{ICEServers: extra}).makeRTCConfiguration(sfu, nil)
		require.Equal(t, []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}, Credential: ""},
			{
				URLs:       []string{"turn:turn.example.com:3478?transport=udp", "turns:turn.example.com:443?transport=tcp"},
				Username:   "user",
				Credential: "pass",
			},
		}, config.ICEServers)
		require.Len(t, sfu, 1, "the SFU's list must not be modified")
	})

	t.Run("DisableTURN filters them too", func(t *testing.T) {
		config, _ := engine(signalling.ConnectParams{ICEServers: extra, DisableTURN: true}).makeRTCConfiguration(sfu, nil)
		require.Equal(t, []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}, Credential: ""}}, config.ICEServers)
	})
}

func TestSetICEServersReplacesThem(t *testing.T) {
	e := &RTCEngine{connectionManager: &connectionManager{
		incomingRequestParams: connectionRequestParams{connectParams: signalling.ConnectParams{
			ICEServers: []*livekit.ICEServer{{Urls: []string{"turn:turn.example.com:3478"}, Username: "old", Credential: "old"}},
		}},
	}}

	e.state = connectionManagerStateResuming
	e.recovering = true
	require.NoError(t, e.RefreshICEServers([]*livekit.ICEServer{{
		Urls: []string{"turn:turn.example.com:3478"}, Username: "new", Credential: "new",
	}}))

	config, _ := e.makeRTCConfiguration(nil, nil)
	require.Equal(t, []webrtc.ICEServer{
		{URLs: []string{"turn:turn.example.com:3478"}, Username: "new", Credential: "new"},
	}, config.ICEServers)
}

func TestRefreshICEServersRejectsDisconnectedRoom(t *testing.T) {
	room := NewRoom(nil)
	servers := []*livekit.ICEServer{{Urls: []string{"stun:relay.example.com"}}}
	invalid := []*livekit.ICEServer{nil}
	require.ErrorIs(t, room.RefreshICEServers(servers), ErrNoPeerConnection)
	require.ErrorIs(t, room.RefreshICEServers(invalid), ErrNoPeerConnection)
	room.Disconnect()
	require.ErrorIs(t, room.RefreshICEServers(servers), ErrNoPeerConnection)
	require.ErrorIs(t, room.RefreshICEServers(invalid), ErrNoPeerConnection)
	require.Empty(t, room.engine.getConnectParams().ICEServers)
	require.False(t, room.engine.iceRefreshPending())
	require.False(t, room.engine.isRecovering())
}

func TestRefreshICEServersRejectsInvalidReplacement(t *testing.T) {
	e := NewRTCEngine(false, nil, func() string { return "" }, nil)
	t.Cleanup(e.Close)
	initial := []*livekit.ICEServer{{Urls: []string{"stun:first.example.com"}}}
	e.setIncomingRequestParams(context.Background(), "", "", &signalling.ConnectParams{ICEServers: initial}, true, nil)
	e.setConnected(nil)
	for _, invalid := range []*livekit.ICEServer{
		nil,
		{Urls: []string{"invalid"}},
		{Urls: []string{"turn:relay.example.com"}, Credential: "pass"},
		{Urls: []string{"turns:relay.example.com"}, Username: "user"},
	} {
		require.Error(t, e.RefreshICEServers([]*livekit.ICEServer{initial[0], invalid}))
		require.Equal(t, initial, e.getConnectParams().ICEServers)
		require.False(t, e.iceRefreshPending())
		require.False(t, e.isRecovering())
	}
}

func TestRefreshICEServersWithDisableTURN(t *testing.T) {
	e := NewRTCEngine(false, nil, func() string { return "" }, nil)
	t.Cleanup(e.Close)
	e.setIncomingRequestParams(context.Background(), "", "", &signalling.ConnectParams{
		DisableTURN: true,
		ICEServers:  []*livekit.ICEServer{{Urls: []string{"stun:old.example.com"}}},
	}, true, nil)
	require.NoError(t, e.configure(nil, nil, nil))
	e.setConnected(nil)
	require.True(t, e.requestRecovery(false, nil))
	defer e.stopRecoveryWorker()

	// Neither the mixed entry nor the TURN-only entry needs credentials.
	servers := []*livekit.ICEServer{
		{Urls: []string{"stun:new.example.com", "turn:relay.example.com"}},
		{Urls: []string{"turns:relay.example.com"}},
	}
	require.NoError(t, e.RefreshICEServers(servers))
	require.Equal(t, "turn:relay.example.com", servers[0].Urls[1], "do not modify the caller's URLs")
	require.ErrorIs(t, e.RefreshICEServers([]*livekit.ICEServer{
		servers[1],
		{Urls: []string{"invalid", "turn:relay.example.com"}},
	}), ErrInvalidParameter)
	require.NoError(t, e.OnReconnectResponse(&livekit.ReconnectResponse{}))
	for _, peer := range []*PCTransport{e.publisher, e.subscriber} {
		require.Equal(t, []webrtc.ICEServer{
			{URLs: []string{"stun:new.example.com"}, Credential: ""},
		}, peer.pc.GetConfiguration().ICEServers)
	}
}

func TestRefreshICEServersDuringRecovery(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := "resume"
		if full {
			name = "reconnect"
		}
		t.Run(name, func(t *testing.T) {
			e := NewRTCEngine(false, nil, func() string { return "" }, nil)
			t.Cleanup(e.Close)
			region := &livekit.RegionInfo{Url: "ws://example.com"}
			e.setConnected(region)
			// Hold the worker slot so we can place each refresh precisely.
			require.True(t, e.requestRecovery(full, nil))
			defer e.stopRecoveryWorker()
			require.NoError(t, e.RefreshICEServers([]*livekit.ICEServer{{Urls: []string{"stun:first.example.com"}}}))
			require.NoError(t, e.configure(nil, nil, nil))
			if !full {
				require.NoError(t, e.OnReconnectResponse(&livekit.ReconnectResponse{}))
			}

			// These arrive after configuration but before the worker settles.
			require.NoError(t, e.RefreshICEServers(nil))
			latest := []*livekit.ICEServer{{
				Urls: []string{"turns:last.example.com:443"}, Username: "new", Credential: "new",
			}}
			require.NoError(t, e.RefreshICEServers(latest))
			latest[0].Username = "" // caller may reuse the input after return
			if full {
				e.setConnected(region)
			} else {
				e.setResumed(region)
			}
			require.True(t, e.recoveryWorkerShouldContinue())
			require.Equal(t, connectionManagerStateResuming, e.state)
			require.NoError(t, e.OnReconnectResponse(&livekit.ReconnectResponse{}))
			for _, peer := range []*PCTransport{e.publisher, e.subscriber} {
				require.Equal(t, []webrtc.ICEServer{{
					URLs: []string{"turns:last.example.com:443"}, Username: "new", Credential: "new",
				}}, peer.pc.GetConfiguration().ICEServers)
			}
			require.Equal(t, map[string]string{"last.example.com:443": "last.example.com"}, e.iceProxyDialer.serverNames)
			require.True(t, e.setResumed(region))
			require.False(t, e.recoveryWorkerShouldContinue(), "only one follow-up resume is needed")
		})
	}
}

// Older servers resume without delivering OnReconnectResponse.
type legacyResumeTransport struct {
	signalling.SignalTransport
	start func()
}

func (s *legacyResumeTransport) Reconnect(context.Context, string, string, signalling.ConnectParams, string) error {
	return nil
}

func (s *legacyResumeTransport) Start() { s.start() }

func TestRefreshICEServersOnLegacyResume(t *testing.T) {
	e := NewRTCEngine(false, nil, func() string { return "" }, nil)
	t.Cleanup(e.Close)
	region := &livekit.RegionInfo{Url: "ws://example.com"}
	e.setIncomingRequestParams(context.Background(), region.Url, "", &signalling.ConnectParams{
		ConnectTimeout: time.Millisecond,
		ICEServers: []*livekit.ICEServer{{
			Urls: []string{"turns:old.example.com:443"}, Username: "old", Credential: "old",
		}},
	}, true, nil)
	primary := true
	require.NoError(t, e.configure(nil, nil, &primary))
	require.NoError(t, e.OnReconnectResponse(&livekit.ReconnectResponse{
		IceServers:          []*livekit.ICEServer{{Urls: []string{"stun:sfu.example.com"}}},
		ClientConfiguration: &livekit.ClientConfiguration{ForceRelay: livekit.ClientConfigSetting_ENABLED},
	}))
	e.setConnected(region)
	require.True(t, e.requestRecovery(false, nil))
	defer e.stopRecoveryWorker()
	require.NoError(t, e.RefreshICEServers([]*livekit.ICEServer{{
		Urls: []string{"turns:new.example.com:443"}, Username: "new", Credential: "new",
	}}))
	started := false
	e.signalTransport = &legacyResumeTransport{SignalTransport: e.signalTransport, start: func() {
		started = true
		for _, peer := range []*PCTransport{e.publisher, e.subscriber} {
			config := peer.pc.GetConfiguration()
			require.Equal(t, webrtc.ICETransportPolicyRelay, config.ICETransportPolicy)
			require.Equal(t, []webrtc.ICEServer{
				{URLs: []string{"stun:sfu.example.com"}, Credential: ""},
				{URLs: []string{"turns:new.example.com:443"}, Username: "new", Credential: "new"},
			}, config.ICEServers)
		}
		require.Equal(t, map[string]string{"new.example.com:443": "new.example.com"}, e.iceProxyDialer.serverNames)
	}}
	// No remote peer: only exercise the resume up to the connection wait.
	require.ErrorIs(t, e.resumeConnection(), ErrConnectionTimeout)
	require.True(t, started)
}

func TestConnectParamsJSONOmitsICEServers(t *testing.T) {
	b, err := json.Marshal(signalling.ConnectParams{ICEServers: []*livekit.ICEServer{{
		Urls: []string{"turn:turn.example.com:3478"}, Username: "user", Credential: "secret",
	}}})
	require.NoError(t, err)
	require.NotContains(t, string(b), "secret")
	require.NotContains(t, string(b), "ICEServers")
}
