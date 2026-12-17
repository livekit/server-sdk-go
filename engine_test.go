package lksdk

import (
	"encoding/json"
	"testing"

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
		config := engine(signalling.ConnectParams{ICEServers: extra}).makeRTCConfiguration(sfu, nil)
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
		config := engine(signalling.ConnectParams{ICEServers: extra, DisableTURN: true}).makeRTCConfiguration(sfu, nil)
		require.Equal(t, []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}, Credential: ""}}, config.ICEServers)
	})
}

func TestConnectParamsJSONOmitsICEServers(t *testing.T) {
	b, err := json.Marshal(signalling.ConnectParams{ICEServers: []*livekit.ICEServer{{
		Urls: []string{"turn:turn.example.com:3478"}, Username: "user", Credential: "secret",
	}}})
	require.NoError(t, err)
	require.NotContains(t, string(b), "secret")
	require.NotContains(t, string(b), "ICEServers")
}
