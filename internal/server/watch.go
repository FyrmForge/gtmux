package server

import (
	"encoding/gob"
	"net"
	"reflect"
	"sync"
	"time"

	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// Timings of a watch connection. Vars so tests can shrink them.
var (
	watchEvery        = time.Second
	watchWriteTimeout = 10 * time.Second // a peer that takes longer to accept a write is dead
	watchPreviewWait  = 3 * time.Second
)

// refreshSnapshots makes every session report its summary now. Sessions only
// self-report on their tick while some client wants snapshots, so without this
// the first snapshot of a watch that is the only widget client would be empty
// or stale. Bounded: a frozen or wedged session just misses this round.
func (r *registry) refreshSnapshots() {
	r.mu.Lock()
	ss := make([]*session, 0, len(r.sessions))
	for _, s := range r.sessions {
		ss = append(ss, s)
	}
	r.mu.Unlock()
	deadline := time.After(2 * time.Second)
	var dones []chan struct{}
	for _, s := range ss {
		d := make(chan struct{})
		select {
		case s.events <- snapNowEvent{done: d}:
			dones = append(dones, d)
		case <-s.gone:
		case <-deadline:
			return
		}
	}
	for _, d := range dones {
		select {
		case <-d:
		case <-deadline:
			return
		}
	}
}

// watch serves a Watch connection on the connection goroutine: a StateSnapshot
// at once and then whenever it changed, plus Ping and PreviewRequest replies,
// until the peer goes away. The gob encoder has one writer (the goroutine
// below); everything else queues on out and drops when it is full, so a slow
// peer costs a bounded queue and never stalls a session.
func (r *registry) watch(conn net.Conn, dec *gob.Decoder, enc *gob.Encoder) {
	r.wantSnapshot(1)
	defer r.wantSnapshot(-1)

	done := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(done); conn.Close() }) }
	defer stop()
	out := make(chan *proto.ServerMsg, 16)
	queue := func(m *proto.ServerMsg) bool {
		select {
		case out <- m:
			return true
		default:
			return false
		}
	}
	var wg sync.WaitGroup
	defer wg.Wait() // runs after stop: both goroutines see the closed conn

	wg.Add(2)
	go func() { // the only writer
		defer wg.Done()
		defer stop()
		for {
			select {
			case <-done:
				return
			case m := <-out:
				conn.SetWriteDeadline(time.Now().Add(watchWriteTimeout))
				if enc.Encode(m) != nil {
					return
				}
			}
		}
	}()
	prev := make(chan string, 1) // latest preview request wins
	go func() {                  // reads, so a closed connection is noticed while idle
		defer wg.Done()
		defer stop()
		for {
			var m proto.ClientMsg
			if dec.Decode(&m) != nil {
				return
			}
			switch {
			case m.Ping != nil:
				queue(&proto.ServerMsg{Pong: &proto.Pong{Sent: m.Ping.Sent}})
			case m.Preview != nil:
				select {
				case <-prev:
				default:
				}
				prev <- m.Preview.Target // only this goroutine sends, so a slot was just freed
			}
		}
	}()
	// Not in wg: previewScreen may be stuck on a wedged session; it returns when
	// that session answers or dies, and the send below gives up on done.
	go func() {
		for {
			select {
			case <-done:
				return
			case t := <-prev:
				name, id := splitPreviewTarget(t)
				var lines []emu.Line
				if s, ok := r.get(name); ok {
					lines = s.previewScreen(id)
				}
				select {
				case <-done:
					return
				default:
				}
				queue(&proto.ServerMsg{Preview: &proto.Preview{Target: t, Lines: lines}})
			}
		}
	}()

	r.refreshSnapshots()
	var last *proto.StateSnapshot
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		snap := &proto.StateSnapshot{Sessions: r.allSnapshots(), Options: r.userOptsCopy()}
		if last == nil || !reflect.DeepEqual(last, snap) {
			if queue(&proto.ServerMsg{Feed: snap}) {
				last = snap
			}
		}
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}
