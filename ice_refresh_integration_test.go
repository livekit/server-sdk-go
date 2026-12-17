package lksdk

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

// Exercise the recovery path without requiring an external TURN provider.
// TestSetICEServersReplacesThem covers the resulting ICE configuration.
func TestRefreshICEServersPreservesRPCAndData(t *testing.T) {
	if apiKey == "" {
		t.Skip("requires a local LiveKit server and LIVEKIT_KEYS")
	}
	events := make(chan string, 4)
	device, err := createAgent(t.Name(), &RoomCallback{
		OnSignalReconnecting: func() { events <- "resuming" },
		OnReconnecting:       func() { events <- "restarting" },
		OnReconnected:        func() { events <- "connected" },
	}, "device", WithAutoSubscribe(false))
	require.NoError(t, err)
	defer device.Disconnect()
	sid := device.LocalParticipant.SID()
	require.NoError(t, device.RegisterRpcMethod("echo", func(req RpcInvocationData) (string, error) {
		return req.Payload, nil
	}))

	packets := make(chan string, 2)
	cb := NewRoomCallback()
	cb.OnDataPacket = func(packet DataPacket, _ DataReceiveParams) {
		if data, ok := packet.(*UserDataPacket); ok {
			packets <- string(data.Payload)
		}
	}
	viewer, err := createAgent(t.Name(), cb, "viewer")
	require.NoError(t, err)
	defer viewer.Disconnect()

	expect := func(ch <-chan string, want string) {
		t.Helper()
		select {
		case got := <-ch:
			require.Equal(t, want, got)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	roundTrip := func(payload string) {
		t.Helper()
		reply, err := viewer.LocalParticipant.PerformRpc(PerformRpcParams{
			DestinationIdentity: "device", Method: "echo", Payload: payload,
		})
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.Equal(t, payload, *reply)
		require.NoError(t, device.LocalParticipant.PublishDataPacket(UserData([]byte(payload)), WithDataPublishReliable(true)))
		expect(packets, payload)
	}

	roundTrip("before")
	require.Error(t, device.RefreshICEServers([]*livekit.ICEServer{{Urls: []string{"turn:relay.example.com"}}}))
	require.False(t, device.engine.isRecovering())
	roundTrip("after rejected refresh")
	require.NoError(t, device.RefreshICEServers(nil))
	expect(events, "resuming")
	expect(events, "connected")
	require.Equal(t, sid, device.LocalParticipant.SID())
	roundTrip("after")
}
