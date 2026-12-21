package lksdk

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v5"
	"google.golang.org/protobuf/proto"
)

func TestCallbackGateHoldsThenRunsInOrder(t *testing.T) {
	g := &callbackGate{}
	var mu sync.Mutex
	var got []string
	add := func(s string) { mu.Lock(); got = append(got, s); mu.Unlock() }
	cb := NewRoomCallback()
	cb.OnReconnecting = func() { add("reconnecting") }
	cb.OnRoomMetadataChanged = func(m string) { add("metadata " + m) }
	cb.OnTrackMuted = func(TrackPublication, Participant) { add("muted") } // a ParticipantCallback field
	w := g.wrap(cb)
	w.OnReconnecting()
	w.OnRoomMetadataChanged("a")
	w.OnTrackMuted(nil, nil)
	mu.Lock()
	if len(got) != 0 {
		t.Fatalf("callbacks ran while the gate held them: %v", got)
	}
	mu.Unlock()
	g.open()
	w.OnRoomMetadataChanged("b")
	waitGateOpen(t, g)
	w.OnRoomMetadataChanged("c")
	mu.Lock()
	defer mu.Unlock()
	if want := "reconnecting,metadata a,muted,metadata b,metadata c"; strings.Join(got, ",") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}

// waitGateOpen waits up to 5 s for the gate's replay to finish.
func waitGateOpen(t *testing.T, g *callbackGate) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.Lock()
		st := g.state
		g.mu.Unlock()
		if st == gateOpen {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gate's replay hasn't finished after 5 s (state %d)", st)
		}
		time.Sleep(time.Millisecond)
	}
}

// A held callback that never returns delays neither open() nor, past the gate's patience, the calls
// behind it.
func TestCallbackGateReplayOutlivesABlockingCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &callbackGate{patience: 50 * time.Millisecond}
		release := make(chan struct{})
		defer close(release)
		var blocked atomic.Bool
		later := make(chan struct{}, 2)
		cb := NewRoomCallback()
		cb.OnTrackSubscribed = func(*webrtc.TrackRemote, *RemoteTrackPublication, *RemoteParticipant) {
			blocked.Store(true)
			<-release // reads a track until it ends
		}
		cb.OnDisconnected = func() { later <- struct{}{} }
		w := g.wrap(cb)
		w.OnTrackSubscribed(nil, nil, nil)
		w.OnDisconnected() // held behind the blocking call
		openGateWithoutWaiting(t, g)
		w.OnDisconnected() // queued behind the replay
		deadline := time.After(time.Second)
		for i := range 2 {
			select {
			case <-later:
			case <-deadline:
				t.Fatalf("a call behind a blocking callback hasn't run (%d of 2 ran)", i)
			}
		}
		if !blocked.Load() {
			t.Fatal("the blocking callback never ran")
		}
	})
}

// Each producer's calls run in its order across open(), with many producers calling while the
// replay runs.
func TestCallbackGateKeepsEachCallersOrderAcrossOpen(t *testing.T) {
	for round := 0; round < 200; round++ {
		g := &callbackGate{}
		const producers, per = 4, 200
		var mu sync.Mutex
		last := make([]int, producers)
		for i := range last {
			last[i] = -1
		}
		var bad, ran atomic.Int32
		cb := NewRoomCallback()
		cb.OnRoomMoved = func(p, seq string) {
			pi, si := int(p[0]-'0'), 0
			for _, c := range seq {
				si = si*10 + int(c-'0')
			}
			mu.Lock()
			if si != last[pi]+1 {
				bad.Add(1)
			}
			last[pi] = si
			mu.Unlock()
			ran.Add(1)
		}
		w := g.wrap(cb)
		var wg sync.WaitGroup
		for p := 0; p < producers; p++ {
			wg.Add(1)
			go func(p int) {
				defer wg.Done()
				for s := 0; s < per; s++ {
					w.OnRoomMoved(string(rune('0'+p)), strconv.Itoa(s))
				}
			}(p)
		}
		time.Sleep(time.Duration(round%5) * 50 * time.Microsecond)
		g.open()
		wg.Wait()
		waitGateOpen(t, g)
		if bad.Load() != 0 || ran.Load() != producers*per {
			t.Fatalf("round %d: %d out-of-order calls, %d of %d ran", round, bad.Load(), ran.Load(), producers*per)
		}
	}
}

// Every func field of RoomCallback, including the embedded ParticipantCallback's and any added
// later, goes through the gate. A field with results or a callback struct embedded by pointer,
// which wrap doesn't handle, fails here.
func TestCallbackGateCoversEveryFuncField(t *testing.T) {
	var cb RoomCallback
	var ran []string
	var set func(v reflect.Value, path string)
	set = func(v reflect.Value, path string) {
		for i := 0; i < v.NumField(); i++ {
			f, sf := v.Field(i), v.Type().Field(i)
			name := path + sf.Name
			switch {
			case f.Kind() == reflect.Struct && sf.Anonymous:
				set(f, name+".")
			case f.Kind() == reflect.Func:
				ft := f.Type()
				f.Set(reflect.MakeFunc(ft, func([]reflect.Value) []reflect.Value {
					ran = append(ran, name)
					out := make([]reflect.Value, ft.NumOut())
					for j := range out {
						out[j] = reflect.Zero(ft.Out(j))
					}
					return out
				}))
			case f.Kind() == reflect.Ptr && sf.Anonymous:
				t.Errorf("%s: embedded by pointer, not wrapped", name)
			}
		}
	}
	set(reflect.ValueOf(&cb).Elem(), "")
	w := (&callbackGate{}).wrap(&cb)
	var call func(v reflect.Value)
	call = func(v reflect.Value) {
		for i := 0; i < v.NumField(); i++ {
			f, sf := v.Field(i), v.Type().Field(i)
			switch {
			case f.Kind() == reflect.Struct && sf.Anonymous:
				call(f)
			case f.Kind() == reflect.Func:
				args := make([]reflect.Value, f.Type().NumIn())
				for j := range args {
					args[j] = reflect.Zero(f.Type().In(j))
				}
				f.Call(args)
			}
		}
	}
	call(reflect.ValueOf(w).Elem())
	if len(ran) != 0 {
		t.Fatalf("ran through a holding gate: %v", ran)
	}
}

func TestCallbackGateDropsHeldAndLaterCalls(t *testing.T) {
	g := &callbackGate{}
	var n atomic.Int32
	cb := NewRoomCallback()
	cb.OnDisconnected = func() { n.Add(1) }
	w := g.wrap(cb)
	w.OnDisconnected()
	g.drop()
	w.OnDisconnected()
	if n.Load() != 0 {
		t.Fatalf("a dropped gate ran %d callbacks", n.Load())
	}
	if g.wrap(nil) != nil {
		t.Fatal("a nil callback wrapped to something")
	}
}

// silentAfterJoin sends a snapshot with an existing publication, runs script,
// then only drains the connection. Without an offer, the join times out.
func silentAfterJoin(t *testing.T, script func(c *websocket.Conn)) string {
	t.Helper()
	stop := make(chan struct{})
	var mu sync.Mutex
	var conns []*websocket.Conn
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "validate") {
			w.WriteHeader(http.StatusOK)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if r.URL.Query().Get("reconnect") != "1" {
			writeSignalResponse(c, &livekit.SignalResponse{Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{
				Room:        &livekit.Room{Name: "r", Sid: "RM_fake"},
				Participant: &livekit.ParticipantInfo{Sid: "PA_me", Identity: "me"},
				OtherParticipants: []*livekit.ParticipantInfo{{
					Sid: "PA_existing", Identity: "existing", State: livekit.ParticipantInfo_ACTIVE,
					Tracks: []*livekit.TrackInfo{{Sid: "TR_existing", Type: livekit.TrackType_AUDIO}},
				}},
				SubscriberPrimary: true,
				ServerInfo:        &livekit.ServerInfo{Version: "1.9.0"},
			}}})
			script(c)
		}
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		close(stop)
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		srv.Close()
	})
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func writeSignalResponse(c *websocket.Conn, m *livekit.SignalResponse) {
	b, _ := proto.Marshal(m)
	_ = c.WriteMessage(websocket.BinaryMessage, b)
}

// countedCallback counts every RoomCallback a failed connect could fire.
func countedCallback(n *atomic.Int32) *RoomCallback {
	cb := NewRoomCallback()
	inc := func() { n.Add(1) }
	cb.OnTrackPublished = func(*RemoteTrackPublication, *RemoteParticipant) { inc() }
	cb.OnDisconnected = inc
	cb.OnDisconnectedWithReason = func(DisconnectionReason) { inc() }
	cb.OnParticipantConnected = func(*RemoteParticipant) { inc() }
	cb.OnParticipantDisconnected = func(*RemoteParticipant) { inc() }
	cb.OnReconnecting = inc
	cb.OnReconnected = inc
	cb.OnSignalReconnecting = inc
	return cb
}

func callbackConnectors() map[string]func(string, *RoomCallback) (*Room, error) {
	return map[string]func(url string, cb *RoomCallback) (*Room, error){
		"token": func(url string, cb *RoomCallback) (*Room, error) {
			return ConnectToRoomWithToken(url, "token", cb, WithConnectTimeout(time.Second))
		},
		"info": func(url string, cb *RoomCallback) (*Room, error) {
			return ConnectToRoom(url, ConnectInfo{APIKey: "k", APISecret: "a-secret-of-thirty-two-characters!", RoomName: "r", ParticipantIdentity: "me"},
				cb, WithConnectTimeout(time.Second))
		},
	}
}

// What the server sends during a join that then fails reaches none of the caller's callbacks,
// through either ConnectToRoom. (A Leave asking to resume isn't a case: the engine ignores it
// during the first join, so it fires nothing with or without the gate.)
func TestAFailedConnectFiresNoCallbacksForWhatCameDuringTheJoin(t *testing.T) {
	during := map[string]*livekit.SignalResponse{
		"leave": {Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{
			Action: livekit.LeaveRequest_DISCONNECT, Reason: livekit.DisconnectReason_DUPLICATE_IDENTITY,
		}}},
		"participant": {Message: &livekit.SignalResponse_Update{Update: &livekit.ParticipantUpdate{
			Participants: []*livekit.ParticipantInfo{{Sid: "PA_other", Identity: "other", State: livekit.ParticipantInfo_ACTIVE}},
		}}},
	}
	for what, msg := range during {
		for how, connect := range callbackConnectors() {
			t.Run(what+"/"+how, func(t *testing.T) {
				url := silentAfterJoin(t, func(c *websocket.Conn) {
					time.Sleep(100 * time.Millisecond)
					writeSignalResponse(c, msg)
				})
				var n atomic.Int32
				room, err := connect(url, countedCallback(&n))
				if err == nil {
					room.Disconnect()
					t.Fatal("a join the server never completed succeeded")
				}
				time.Sleep(500 * time.Millisecond)
				if c := n.Load(); c != 0 {
					t.Fatalf("a connect that failed (%v) fired %d callbacks", err, c)
				}
			})
		}
	}
}
