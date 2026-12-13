package lksdk

import (
	"encoding/json"
	"testing"

	"github.com/pion/webrtc/v4"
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

func TestSetICEServersReplacesThem(t *testing.T) {
	e := &RTCEngine{connectionManager: &connectionManager{
		incomingRequestParams: connectionRequestParams{connectParams: signalling.ConnectParams{
			ICEServers: []*livekit.ICEServer{{Urls: []string{"turn:turn.example.com:3478"}, Username: "old", Credential: "old"}},
		}},
	}}

	e.connectionManager.setICEServers([]*livekit.ICEServer{{
		Urls: []string{"turn:turn.example.com:3478"}, Username: "new", Credential: "new",
	}})

	config := e.makeRTCConfiguration(nil, nil)
	require.Equal(t, []webrtc.ICEServer{
		{URLs: []string{"turn:turn.example.com:3478"}, Username: "new", Credential: "new"},
	}, config.ICEServers)
}

func TestConnectParamsJSONOmitsICEServers(t *testing.T) {
	b, err := json.Marshal(signalling.ConnectParams{ICEServers: []*livekit.ICEServer{{
		Urls: []string{"turn:turn.example.com:3478"}, Username: "user", Credential: "secret",
	}}})
	require.NoError(t, err)
	require.NotContains(t, string(b), "secret")
	require.NotContains(t, string(b), "ICEServers")
}
