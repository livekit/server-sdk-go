package signalling

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
)

func joinWithSignalPeer(t *testing.T, ctx context.Context, serve func(*websocket.Conn)) (*signalTransportWebSocket, error) {
	t.Helper()
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		serve(c)
	}))
	t.Cleanup(srv.Close)

	tr := NewSignalTransportWebSocket(SignalTransportWebSocketParams{
		Logger:        logger.GetLogger(),
		Version:       "test",
		Protocol:      16,
		Signalling:    NewSignalling(SignallingParams{Logger: logger.GetLogger()}),
		SignalHandler: &signalhandlerUnimplemented{},
	}).(*signalTransportWebSocket)
	t.Cleanup(tr.Close)
	done := make(chan error, 1)
	go func() {
		done <- tr.Join(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), "token", ConnectParams{}, nil, webrtc.SessionDescription{})
	}()
	select {
	case err := <-done:
		return tr, err
	case <-time.After(5 * time.Second):
		t.Fatal("the join is still waiting after 5 s")
		return nil, nil
	}
}

func TestAJoinCutShortClosesItsConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	closed := make(chan struct{})
	_, err := joinWithSignalPeer(t, ctx, func(c *websocket.Conn) {
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				close(closed)
				return
			}
		}
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Check before tr.Close runs in cleanup. The transport must close the socket itself.
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the transport left the connection open after the join was cut short")
	}
}

func TestCancelDuringFirstSignalRead(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("join abandoned")
	_, err := joinWithSignalPeer(t, ctx, func(c *websocket.Conn) {
		// A pong proves the client is inside ReadMessage, past the dial and upgrade.
		c.SetPongHandler(func(string) error {
			cancel(cause)
			return nil
		})
		_ = c.WriteMessage(websocket.PingMessage, nil)
		_, _, _ = c.ReadMessage()
	})
	require.ErrorIs(t, err, cause)
}

func TestCancelAfterSignalJoinKeepsConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr, err := joinWithSignalPeer(t, ctx, func(c *websocket.Conn) {
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"join":{}}`))
		<-ctx.Done()
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"refreshToken":"next"}`))
	})
	require.NoError(t, err)

	// The engine cancels the attempt context as soon as Join returns. Wait for
	// any callback started by cancel to finish before testing the next read.
	synctest.Test(t, func(*testing.T) { cancel() })
	msg, err := tr.readResponse()
	require.NoError(t, err)
	require.Equal(t, "next", msg.(*livekit.SignalResponse).GetRefreshToken())
}

func TestFirstSignalReadPreservesPeerClose(t *testing.T) {
	_, err := joinWithSignalPeer(t, context.Background(), func(c *websocket.Conn) {
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "refused"))
	})
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
	require.Equal(t, "refused", closeErr.Text)
}
