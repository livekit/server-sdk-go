package lksdk

import (
	"reflect"
	"sync"
	"time"

	"github.com/pion/webrtc/v5"
)

// callbackGate holds a room's callbacks until ConnectToRoom succeeds. A failed
// join drops both the held calls and later arrivals. On success a goroutine
// replays the calls in order, including arrivals during replay, so a handler
// can't keep ConnectToRoom from returning.
//
// There is one patience budget for the entire replay. After it expires,
// independent handlers can overlap, just as they can outside the gate. In
// particular, an OnTrackSubscribed that reads until EOF must not delay other
// tracks or OnDisconnected. Ordinary updates on the signal goroutine
// share one FIFO, even across kinds, participants and publications. The
// data channel, reconnect worker and terminal disconnect pair each have
// a separate FIFO. Recovery can report disconnect independently of signals.
type callbackGate struct {
	mu    sync.Mutex
	state int // gateHolding, gateReplaying, gateOpen or gateDropped
	held  []gatedCallback

	// A key is present while its replayed callback is running. Later calls
	// for that key queue here instead of blocking the caller or other keys.
	running map[any][]func()

	// A publication is present from the time its publish callback queues
	// until it returns. Only readers of that publication need to wait.
	publishing map[*RemoteTrackPublication][]func()

	patience time.Duration // replayPatience if zero
}

type gatedCallback struct {
	key                any // nil only for independent calls
	run                func()
	publish, subscribe *RemoteTrackPublication
}

const (
	gateHolding = iota
	gateReplaying
	gateOpen
	gateDropped
)

const replayPatience = 250 * time.Millisecond

// wrap returns a copy of cb whose callbacks go through the gate. Callbacks return nothing, so a
// held call loses nothing but its timing.
func (g *callbackGate) wrap(cb *RoomCallback) *RoomCallback {
	if cb == nil {
		return nil
	}
	out := *cb
	g.wrapFuncs(reflect.ValueOf(&out).Elem())
	return &out
}

func (g *callbackGate) wrapFuncs(v reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		switch {
		case f.Kind() == reflect.Struct && v.Type().Field(i).Anonymous:
			g.wrapFuncs(f)
		case f.Kind() == reflect.Func && !f.IsNil() && f.Type().NumOut() == 0 && f.CanSet():
			orig := reflect.ValueOf(f.Interface()) // the function itself, not the field Set replaces
			name := v.Type().Field(i).Name
			f.Set(reflect.MakeFunc(f.Type(), func(args []reflect.Value) []reflect.Value {
				c := gatedCallback{key: callbackKey(name, args), run: func() { orig.Call(args) }}
				switch name {
				case "OnTrackPublished":
					c.publish = args[0].Interface().(*RemoteTrackPublication)
				case "OnTrackSubscribed":
					c.subscribe = args[1].Interface().(*RemoteTrackPublication)
				}
				g.call(c)
				return nil
			}))
		}
	}
}

// Keys are local to one room's gate. Default to signal order so adding
// an inline callback cannot accidentally turn it into an independent one.
type signalKey struct{}
type dataChannelKey struct{}
type reconnectKey struct{}
type disconnectKey struct{}

func callbackKey(name string, args []reflect.Value) any {
	switch name {
	case "OnDataReceived", "OnDataPacket", "OnTranscriptionReceived":
		return dataChannelKey{}
	case "OnDisconnected", "OnDisconnectedWithReason":
		// A replayed signal handler may be waiting for shutdown. Keep
		// the reason behind the disconnect, independent of that handler.
		return disconnectKey{}
	case "OnReconnecting", "OnSignalReconnecting", "OnReconnected":
		return reconnectKey{}
	case "OnParticipantConnected", "OnParticipantDisconnected":
		// The room launches these independently of the signal reader.
		return args[0].Interface()
	case "OnTrackSubscribed", "OnTrackSubscriptionFailed",
		"OnActiveSpeakersChanged", "OnRoomMetadataChanged", "OnRecordingStatusChanged",
		"OnRoomMoved", "OnRoomMovedWithSID":
		// Pion readers, publication polling and explicit go statements.
		// See newRoom for subscriptions deferred to a participant update.
		return nil
	case "OnTrackUnsubscribed":
		return publicationKey(args[1].Interface())
	case "OnTrackPublished", "OnTrackUnpublished", "OnTrackMuted", "OnTrackUnmuted",
		"OnTrackSubscriptionPermissionChanged", "OnLocalTrackPublished",
		"OnLocalTrackUnpublished", "OnLocalTrackSubscribed":
		return publicationKey(args[0].Interface())
	default:
		return signalKey{}
	}
}

// Room publications share the engine's signal stream. Include local
// publishes too: a server mute, subscribe or unpublish can follow them.
// A detached publication has no signal source, only its own lifecycle.
func publicationKey(pub any) any {
	switch p := pub.(type) {
	case *RemoteTrackPublication:
		if p != nil && p.engine == nil {
			return p
		}
	case *LocalTrackPublication:
		if p != nil && p.engine == nil {
			return p
		}
	}
	return signalKey{}
}

// Usually OnTrackSubscribed runs on Pion's goroutine and can read until
// EOF. A track that arrived before its participant can instead be delivered
// inline from OnParticipantUpdate. Only that path shares signal ordering.
func (g *callbackGate) newRoom(cb *RoomCallback) *Room {
	r := NewRoom(g.wrap(cb))
	if cb != nil && cb.OnTrackSubscribed != nil {
		handler := cb.OnTrackSubscribed
		r.signalTrackSubscribed = func(track *webrtc.TrackRemote, pub *RemoteTrackPublication, rp *RemoteParticipant) {
			g.call(gatedCallback{key: signalKey{}, run: func() { handler(track, pub, rp) }})
		}
	}
	return r
}

func (g *callbackGate) call(c gatedCallback) {
	g.mu.Lock()
	if c.publish != nil {
		_, queued := g.running[c.key]
		if g.state == gateHolding || g.state == gateReplaying || queued {
			c.run = g.trackPublishLocked(c.publish, c.run)
		}
	}
	switch g.state {
	case gateHolding, gateReplaying:
		g.held = append(g.held, c)
	case gateOpen:
		if !g.queueBehindLocked(c) {
			g.mu.Unlock()
			c.run()
			return
		}
	}
	g.mu.Unlock()
}

// Track only queued publishes. Live calls with no backlog stay synchronous.
// Wake waiting Pion readers outside the signal FIFO so a read until EOF
// cannot stall later updates.
func (g *callbackGate) trackPublishLocked(pub *RemoteTrackPublication, publish func()) func() {
	if g.publishing == nil {
		g.publishing = make(map[*RemoteTrackPublication][]func())
	}
	g.publishing[pub] = nil
	return func() {
		publish()
		g.mu.Lock()
		readers := g.publishing[pub]
		delete(g.publishing, pub)
		if len(g.publishing) == 0 {
			g.publishing = nil
		}
		g.mu.Unlock()
		for _, read := range readers {
			go read()
		}
	}
}

func (g *callbackGate) queueBehindLocked(c gatedCallback) bool {
	if readers, ok := g.publishing[c.subscribe]; ok {
		g.publishing[c.subscribe] = append(readers, c.run)
		return true
	}
	if queue, ok := g.running[c.key]; ok {
		g.running[c.key] = append(queue, c.run)
		return true
	}
	return false
}

// open starts the replay of the held calls and returns without waiting for it.
func (g *callbackGate) open() {
	g.mu.Lock()
	if g.state != gateHolding {
		g.mu.Unlock()
		return
	}
	if len(g.held) == 0 {
		g.state = gateOpen
		g.mu.Unlock()
		return
	}
	g.state = gateReplaying
	g.running = make(map[any][]func())
	patience := g.patience
	if patience == 0 {
		patience = replayPatience
	}
	timer := time.AfterFunc(patience, g.release)
	g.mu.Unlock()

	go func() {
		g.replay()
		timer.Stop()
	}()
}

func (g *callbackGate) replay() {
	for {
		g.mu.Lock()
		if g.state != gateReplaying {
			g.mu.Unlock()
			return
		}
		if len(g.held) == 0 {
			g.state = gateOpen
			g.held = nil
			g.running = nil
			g.mu.Unlock()
			return
		}
		c := g.held[0]
		g.held[0] = gatedCallback{}
		g.held = g.held[1:]
		if c.key != nil {
			g.running[c.key] = nil
		}
		g.mu.Unlock()
		g.run(c)
	}
}

// release stops waiting for the current callback. Register the remaining
// work before letting live calls through so they can't overtake their keys.
func (g *callbackGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != gateReplaying {
		return
	}
	g.state = gateOpen
	for _, c := range g.held {
		if g.queueBehindLocked(c) {
			continue
		}
		if c.key != nil {
			g.running[c.key] = nil
		}
		go g.run(c)
	}
	g.held = nil
}

// run drains one key's callbacks without holding the gate lock in user code.
func (g *callbackGate) run(c gatedCallback) {
	for {
		c.run()
		if c.key == nil {
			return
		}
		g.mu.Lock()
		q := g.running[c.key]
		if len(q) == 0 {
			delete(g.running, c.key)
			if g.state == gateOpen && len(g.running) == 0 {
				g.running = nil
			}
			g.mu.Unlock()
			return
		}
		c.run = q[0]
		q[0] = nil
		g.running[c.key] = q[1:]
		g.mu.Unlock()
	}
}

// drop discards the held calls and every later one.
func (g *callbackGate) drop() {
	g.mu.Lock()
	g.state = gateDropped
	g.publishing = nil
	g.held = nil
	g.running = nil
	g.mu.Unlock()
}
