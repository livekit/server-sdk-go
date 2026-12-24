package lksdk

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"
	"github.com/pion/webrtc/v5"
	"github.com/pion/webrtc/v5/pkg/media"
)

// A failed connect returns no room, so nothing the room started may be left running.
func TestFailedConnectLeavesNoGoroutines(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "ws://" + l.Addr().String()
	_ = l.Close() // nothing listens there now, so every connect fails at the dial

	before := runtime.NumGoroutine()
	const n = 20
	for i := 0; i < n; i++ {
		if room, err := ConnectToRoomWithToken(url, "token", NewRoomCallback()); err == nil {
			room.Disconnect()
			t.Fatal("connect to a closed port succeeded")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if left := runtime.NumGoroutine() - before; left > 0 {
		t.Fatalf("%d goroutines left after %d failed connects", left, n)
	}
}

// A join that fails after the engine has connected (here the token can't publish, so the
// publish-with-join times out) must leave no participant on the server.
// failPublishWithJoin connects as "p1" with a track its token may not publish, so the join fails
// after the engine has connected, and returns the room's name.
func failPublishWithJoin(t *testing.T, cb *RoomCallback) string {
	t.Helper()
	if apiKey == "" || apiSecret == "" {
		t.Fatal("no LIVEKIT_KEYS; requires a running livekit-server")
	}
	roomName := "failed-connect-" + time.Now().Format("150405.000")
	at := auth.NewAccessToken(apiKey, apiSecret)
	grant := &auth.VideoGrant{RoomJoin: true, Room: roomName}
	grant.SetCanPublish(false)
	at.SetVideoGrant(grant).SetIdentity("p1").SetValidFor(time.Hour)
	token, err := at.ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	track, err := NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	room, err := ConnectToRoomWithToken(host, token, cb,
		WithSinglePeerConnection(), WithTrack(track, &TrackPublicationOptions{Name: "a"}))
	if err == nil {
		room.Disconnect()
		t.Fatal("a publish the token doesn't allow succeeded")
	}
	t.Logf("the connect failed: %v", err)
	return roomName
}

// waitNoParticipants waits up to 3 s for the server to list no one in the room.
func waitNoParticipants(t *testing.T, roomName string) {
	t.Helper()
	rs := NewRoomServiceClient(strings.Replace(host, "ws", "http", 1), apiKey, apiSecret)
	deadline := time.Now().Add(3 * time.Second)
	for {
		res, err := rs.ListParticipants(context.Background(), &livekit.ListParticipantsRequest{Room: roomName})
		if err == nil && len(res.Participants) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server still lists the participant 3 s after the failed connect (%v, %v)", res, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestFailedConnectAfterJoinLeavesNoParticipant(t *testing.T) {
	waitNoParticipants(t, failPublishWithJoin(t, NewRoomCallback()))
}

// A connect that fails returns an error and no room, so the room's own disconnect, and the
// server's answer to it, mustn't reach the caller's disconnect callbacks.
func TestFailedConnectFiresNoDisconnectCallbacks(t *testing.T) {
	var calls atomic.Int32
	cb := NewRoomCallback()
	cb.OnDisconnected = func() { calls.Add(1) }
	cb.OnDisconnectedWithReason = func(DisconnectionReason) { calls.Add(1) }
	waitNoParticipants(t, failPublishWithJoin(t, cb))
	time.Sleep(time.Second) // the server's leave arrives after it drops the participant
	if n := calls.Load(); n != 0 {
		t.Fatalf("a connect that failed fired %d disconnect callbacks", n)
	}
}

// stallPublishLogger stalls a join for d at its "published track" log, inside the
// publish-with-join wait (after the engine has connected), so the room's events arrive while
// ConnectToRoom's gate holds them.
type stallPublishLogger struct {
	protoLogger.Logger
	d time.Duration
}

func (l stallPublishLogger) with(inner protoLogger.Logger) protoLogger.Logger {
	l.Logger = inner
	return l
}

func (l stallPublishLogger) WithValues(kv ...any) protoLogger.Logger {
	return l.with(l.Logger.WithValues(kv...))
}

func (l stallPublishLogger) WithName(n string) protoLogger.Logger {
	return l.with(l.Logger.WithName(n))
}

func (l stallPublishLogger) WithComponent(c string) protoLogger.Logger {
	return l.with(l.Logger.WithComponent(c))
}

func (l stallPublishLogger) Infow(msg string, kv ...any) {
	if msg == "published track" {
		time.Sleep(l.d)
	}
	l.Logger.Infow(msg, kv...)
}

func roomToken(t *testing.T, room, identity string) string {
	t.Helper()
	at := auth.NewAccessToken(apiKey, apiSecret)
	g := &auth.VideoGrant{RoomJoin: true, Room: room}
	g.SetCanPublish(true)
	at.SetVideoGrant(g).SetIdentity(identity).SetValidFor(time.Hour)
	tok, err := at.ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func opusTrack(t *testing.T) *LocalTrack {
	t.Helper()
	tr, err := NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// A connect that succeeds runs the callbacks held during its join, and lets later ones through,
// even when a held one never returns. Here "c" joins while "b" is in its join, and b's
// OnParticipantConnected blocks; then "d" joins after b's connect returned.
func TestASuccessfulConnectRunsHeldAndLaterCallbacks(t *testing.T) {
	if apiKey == "" || apiSecret == "" {
		t.Fatal("no LIVEKIT_KEYS; requires a running livekit-server")
	}
	roomName := "gate-ok-" + time.Now().Format("150405.000")
	release := make(chan struct{})
	defer close(release)
	seen := make(chan string, 4)
	cb := NewRoomCallback()
	cb.OnParticipantConnected = func(rp *RemoteParticipant) {
		seen <- rp.Identity()
		if rp.Identity() == "c" {
			<-release // a handler that doesn't return
		}
	}
	var others []*Room
	defer func() {
		for _, r := range others {
			r.Disconnect()
		}
	}()
	cJoined := make(chan *Room, 1)
	go func() {
		time.Sleep(time.Second) // b is stalled in its publish wait by now
		c, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "c"), NewRoomCallback())
		if err != nil {
			t.Errorf("c: %v", err)
		}
		cJoined <- c
	}()
	type res struct {
		room *Room
		err  error
	}
	done := make(chan res, 1)
	go func() {
		r, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "b"), cb,
			WithSinglePeerConnection(), WithTrack(opusTrack(t), &TrackPublicationOptions{Name: "b"}),
			WithLogger(stallPublishLogger{Logger: protoLogger.GetLogger(), d: 3 * time.Second}))
		done <- res{r, err}
	}()
	var b *Room
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("b's connect failed: %v", r.err)
		}
		b = r.room
	case <-time.After(15 * time.Second):
		t.Fatal("b's connect hasn't returned after 15 s")
	}
	defer b.Disconnect()
	if c := <-cJoined; c != nil {
		others = append(others, c)
	}
	want := map[string]bool{"c": true}
	d, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "d"), NewRoomCallback())
	if err != nil {
		t.Fatalf("d: %v", err)
	}
	others = append(others, d)
	want["d"] = true
	deadline := time.After(10 * time.Second)
	for len(want) > 0 {
		select {
		case id := <-seen:
			delete(want, id)
		case <-deadline:
			t.Fatalf("b's OnParticipantConnected hasn't run for %v after 10 s", want)
		}
	}
}

// examples/echo reads a track inside OnTrackSubscribed until it ends. A track that subscribes
// while ConnectToRoom joins mustn't keep the connect from returning, or hold later callbacks.
func TestAConnectReturnsWhileAHeldTrackHandlerReads(t *testing.T) {
	if apiKey == "" || apiSecret == "" {
		t.Fatal("no LIVEKIT_KEYS; requires a running livekit-server")
	}
	roomName := "gate-echo-" + time.Now().Format("150405.000")
	pub := opusTrack(t)
	a, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "a"), NewRoomCallback())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Disconnect()
	if _, err := a.LocalParticipant.PublishTrack(pub, &TrackPublicationOptions{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				_ = pub.WriteSample(media.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond}, nil)
			}
		}
	}()
	var subscribed atomic.Int32
	later := make(chan struct{}, 1)
	cb := NewRoomCallback()
	cb.OnTrackSubscribed = func(track *webrtc.TrackRemote, _ *RemoteTrackPublication, _ *RemoteParticipant) {
		subscribed.Add(1)
		for {
			if _, _, err := track.ReadRTP(); err != nil {
				return
			}
		}
	}
	cb.OnParticipantConnected = func(rp *RemoteParticipant) {
		if rp.Identity() == "c" {
			later <- struct{}{}
		}
	}
	type res struct {
		room *Room
		err  error
	}
	var b *Room
	for attempt := 1; b == nil; attempt++ {
		done := make(chan res, 1)
		start := time.Now()
		go func() {
			r, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "b"), cb,
				WithSinglePeerConnection(), WithTrack(opusTrack(t), &TrackPublicationOptions{Name: "b"}),
				WithLogger(stallPublishLogger{Logger: protoLogger.GetLogger(), d: 2 * time.Second}))
			done <- res{r, err}
		}()
		select {
		case r := <-done:
			// This scenario's peer connection sometimes misses the connect timeout under -race, with
			// or without the gate (1 in 5 runs ungated); that isn't what this test checks.
			if attempt == 1 && errors.Is(r.err, ErrConnectionTimeout) {
				t.Logf("b's first connect missed its timeout (%v); trying once more", r.err)
				continue
			}
			if r.err != nil {
				t.Fatalf("b's connect failed: %v", r.err)
			}
			b = r.room
			t.Logf("b's connect returned after %v", time.Since(start).Round(time.Millisecond))
		case <-time.After(10 * time.Second):
			t.Fatalf("b's connect hasn't returned after 10 s; OnTrackSubscribed ran %d times (reading the track)", subscribed.Load())
		}
	}
	defer b.Disconnect()
	c, err := ConnectToRoomWithToken(host, roomToken(t, roomName, "c"), NewRoomCallback())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	select {
	case <-later:
	case <-time.After(10 * time.Second):
		t.Fatal("b's OnParticipantConnected for c hasn't run after 10 s")
	}
	if subscribed.Load() == 0 {
		t.Fatal("OnTrackSubscribed never ran, so the held-handler case wasn't exercised")
	}
}
