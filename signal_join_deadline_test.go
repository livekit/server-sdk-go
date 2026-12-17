package lksdk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"google.golang.org/protobuf/proto"
)

// stallServer is a signal server for join deadlines. Its /rtc upgrades and then says nothing, or,
// with refuse, answers 500 at once; its validate endpoint hangs, or answers 200 with validateOK.
// closed receives once for each upgraded connection the client closes.
type stallServer struct {
	url    string
	closed chan struct{}
}

func newStallServer(t *testing.T, refuse, validateOK bool) *stallServer {
	t.Helper()
	s := &stallServer{closed: make(chan struct{}, 16)}
	stop := make(chan struct{})
	var mu sync.Mutex
	var conns []*websocket.Conn
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "validate") {
			if !validateOK {
				select {
				case <-stop:
				case <-r.Context().Done():
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if refuse {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		for { // read, never write
			if _, _, err := c.ReadMessage(); err != nil {
				s.closed <- struct{}{}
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
	s.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return s
}

// joinWithin joins url and fails the test if the join hasn't returned within watchdog, so a hang
// fails here rather than at the package timeout. It returns how long the join took and its error.
func joinWithin(t *testing.T, watchdog time.Duration, ctx context.Context, url string, opts ...ConnectOption) (time.Duration, error) {
	t.Helper()
	room := NewRoom(NewRoomCallback())
	type result struct {
		took time.Duration
		err  error
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		err := room.JoinWithContextAndToken(ctx, url, "token", opts...)
		done <- result{time.Since(start), err}
	}()
	select {
	case r := <-done:
		room.Disconnect()
		if r.err == nil {
			t.Fatal("a join to a server that never answered succeeded")
		}
		return r.took, r.err
	case <-time.After(watchdog):
		t.Fatalf("the join is still waiting after %v", watchdog)
		return 0, nil
	}
}

// A server that upgrades the signal connection and then never answers mustn't hold a connect
// past its timeout, and the client closes the connection it gave up on.
func TestConnectToASilentServerTimesOut(t *testing.T) {
	s := newStallServer(t, false, true)
	took, err := joinWithin(t, 20*time.Second, context.Background(), s.url, WithConnectTimeout(300*time.Millisecond))
	t.Logf("failed after %v: %v", took.Round(time.Millisecond), err)
	select {
	case <-s.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the client left the connection it gave up on open")
	}
}

// With no deadline from the caller, WithConnectTimeout alone bounds an attempt, even when the
// validate endpoint hangs: a join that timed out reports that, without checking the URL.
func TestConnectTimeoutBoundsAJoinWithAHangingValidate(t *testing.T) {
	s := newStallServer(t, false, false)
	took, err := joinWithin(t, 10*time.Second, context.Background(), s.url, WithConnectTimeout(500*time.Millisecond))
	if took > 1500*time.Millisecond {
		t.Fatalf("a join with a 500 ms connect timeout returned after %v: %v", took.Round(time.Millisecond), err)
	}
	t.Logf("returned after %v: %v", took.Round(time.Millisecond), err)
}

// A join refused at once still checks the URL, and that check keeps the caller's deadline when the
// validate endpoint hangs.
func TestARefusedJoinsURLCheckKeepsTheCallersDeadline(t *testing.T) {
	s := newStallServer(t, true, false)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	took, err := joinWithin(t, 10*time.Second, ctx, s.url, WithConnectTimeout(5*time.Second))
	if took > 1500*time.Millisecond {
		t.Fatalf("a join with a 500 ms deadline returned after %v: %v", took.Round(time.Millisecond), err)
	}
	t.Logf("returned after %v: %v", took.Round(time.Millisecond), err)
}

// A join whose context is cancelled (not timed out) while it waits for the peer connection
// returns then, not at its connect timeout.
func TestACancelDuringThePeerConnectionWaitEndsTheJoin(t *testing.T) {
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
		defer c.Close()
		b, _ := proto.Marshal(&livekit.SignalResponse{Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{
			Room:              &livekit.Room{Name: "r", Sid: "RM_fake"},
			Participant:       &livekit.ParticipantInfo{Sid: "PA_me", Identity: "me"},
			SubscriberPrimary: true,
			ServerInfo:        &livekit.ServerInfo{Version: "1.9.0"},
		}}})
		_ = c.WriteMessage(websocket.BinaryMessage, b)
		for { // nothing completes the peer connection
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	took, err := joinWithin(t, 10*time.Second, ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), WithConnectTimeout(5*time.Second))
	if took > 1500*time.Millisecond {
		t.Fatalf("a join cancelled at 300 ms returned after %v: %v", took.Round(time.Millisecond), err)
	}
	t.Logf("returned after %v: %v", took.Round(time.Millisecond), err)
}

// A join the server refuses before the connect timeout still checks the URL, so the error carries
// the server's reason. (A refusal that comes after the timeout doesn't: that attempt reports the
// timeout without the check.)
func TestARefusedJoinStillReportsTheServersReason(t *testing.T) {
	for _, delay := range []time.Duration{0, 400 * time.Millisecond} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "validate") {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("invalid token: the reason"))
				return
			}
			time.Sleep(delay)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		took, err := joinWithin(t, 10*time.Second, context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"),
			WithConnectTimeout(time.Second))
		srv.Close()
		if err == nil {
			t.Fatalf("refusal after %v: the join succeeded", delay)
		}
		if !strings.Contains(err.Error(), "invalid token: the reason") {
			t.Errorf("refusal after %v: the error lacks the server's reason (%v, after %v)", delay, err, took.Round(time.Millisecond))
		}
	}
}
