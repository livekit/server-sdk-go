// Copyright 2026 LiveKit, Inc.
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

package signalling

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/pion/webrtc/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type recordingSignalHandler struct{}

func (recordingSignalHandler) SetLogger(logger.Logger)           {}
func (recordingSignalHandler) HandleMessage(proto.Message) error { return nil }

type nopTransportHandler struct{}

func (nopTransportHandler) OnTransportClose() {}

// slowCloseHandler records closes only after a delay, so a close reported after
// Close() returned is not counted yet when the test checks.
type slowCloseHandler struct {
	closes atomic.Int32
}

func (h *slowCloseHandler) OnTransportClose() {
	time.Sleep(100 * time.Millisecond)
	h.closes.Add(1)
}

// startJoinServer accepts signal connections, sends a JoinResponse on each and
// keeps it open until the client closes it.
func startJoinServer(t *testing.T) string {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		join, _ := proto.Marshal(&livekit.SignalResponse{
			Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{}},
		})
		if conn.WriteMessage(websocket.BinaryMessage, join) != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// A resume replaces the signal connection through Close(). The close of the
// replaced connection must be reported before Close() returns, so the engine
// sees it while the resume is still running rather than after it finished.
func TestCloseIsReportedBeforeCloseReturns(t *testing.T) {
	url := startJoinServer(t)
	log := logger.GetLogger()
	handler := &slowCloseHandler{}
	transport := NewSignalTransportWebSocket(SignalTransportWebSocketParams{
		Logger:                 log,
		Signalling:             NewSignalling(SignallingParams{Logger: log}),
		SignalHandler:          recordingSignalHandler{},
		SignalTransportHandler: handler,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, transport.Join(ctx, url, "token", ConnectParams{}, nil, webrtc.SessionDescription{}))
	transport.Start()

	transport.Close()
	require.Equal(t, int32(1), handler.closes.Load(), "the close was reported after Close() returned")
}

// startStalledServer sends a JoinResponse and then never reads, so a large
// client write blocks once the socket buffers fill.
func startStalledServer(t *testing.T) string {
	upgrader := websocket.Upgrader{}
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		join, _ := proto.Marshal(&livekit.SignalResponse{
			Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{}},
		})
		if conn.WriteMessage(websocket.BinaryMessage, join) != nil {
			return
		}
		<-done // never read another frame
	}))
	t.Cleanup(func() {
		close(done)
		server.Close()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// A peer that stops reading blocks SendMessage inside its write. Close must
// still be able to close the connection to interrupt that write — a resume
// replacing the connection through Close() has a deadline, and Close waiting
// on the write lock would miss it.
func TestCloseInterruptsStalledWrite(t *testing.T) {
	url := startStalledServer(t)
	log := logger.GetLogger()
	transport := NewSignalTransportWebSocket(SignalTransportWebSocketParams{
		Logger:                 log,
		Signalling:             NewSignalling(SignallingParams{Logger: log}),
		SignalHandler:          recordingSignalHandler{},
		SignalTransportHandler: nopTransportHandler{},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, transport.Join(ctx, url, "token", ConnectParams{}, nil, webrtc.SessionDescription{}))
	transport.Start()

	// Far larger than the socket buffers: the write cannot complete while
	// the server refuses to read.
	huge := &livekit.SignalRequest{
		Message: &livekit.SignalRequest_Offer{
			Offer: &livekit.SessionDescription{
				Type: "offer",
				Sdp:  strings.Repeat("x", 64<<20),
			},
		},
	}
	sendErr := make(chan error, 1)
	go func() { sendErr <- transport.SendMessage(huge) }()
	time.Sleep(500 * time.Millisecond)
	select {
	case err := <-sendErr:
		t.Fatalf("write completed against a stalled peer (err=%v); payload too small to block", err)
	default:
	}

	closeDone := make(chan struct{})
	go func() {
		transport.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked behind a stalled write")
	}

	select {
	case err := <-sendErr:
		require.Error(t, err, "interrupted write should report the closed connection")
	case <-time.After(5 * time.Second):
		t.Fatal("stalled write did not return after Close")
	}
}

// A disconnect may run Close() while a join or resume is starting the reader.
// Start() and Close() must agree on readerClosedCh: Close() must never miss
// the reader it is supposed to drain.
func TestStartCloseConcurrent(t *testing.T) {
	url := startJoinServer(t)
	log := logger.GetLogger()
	transport := NewSignalTransportWebSocket(SignalTransportWebSocketParams{
		Logger:                 log,
		Signalling:             NewSignalling(SignallingParams{Logger: log}),
		SignalHandler:          recordingSignalHandler{},
		SignalTransportHandler: nopTransportHandler{},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, transport.Join(ctx, url, "token", ConnectParams{}, nil, webrtc.SessionDescription{}))

	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			transport.Start()
		}()
		go func() {
			defer wg.Done()
			transport.Close()
		}()
		wg.Wait()
	}
}
