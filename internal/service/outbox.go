package service

import (
	"net"
	"sync"
	"time"
)

// BacklogLimit bounds a connection's unsent bytes. A recipient that stops
// reading is disconnected instead of growing the process.
const BacklogLimit = 256 * 1024

// outbox is a connection's ordered, bounded send queue. Pushes never block,
// so they are safe with the state lock held.
type outbox struct {
	conn   net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	frames [][]byte
	size   int
	closed bool
}

func newOutbox(conn net.Conn) *outbox {
	o := &outbox{conn: conn}
	o.cond = sync.NewCond(&o.mu)
	return o
}

// push queues a frame. It reports false when the connection is closed; a
// recipient whose backlog would exceed the limit is disconnected.
func (o *outbox) push(frame []byte) (ok, overflow bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false, false
	}
	if o.size+len(frame) > BacklogLimit {
		o.closed = true
		o.frames = nil
		o.cond.Broadcast()
		o.conn.Close()
		return false, true
	}
	o.frames = append(o.frames, frame)
	o.size += len(frame)
	o.cond.Signal()
	return true, false
}

func (o *outbox) run() {
	for {
		o.mu.Lock()
		for len(o.frames) == 0 && !o.closed {
			o.cond.Wait()
		}
		if len(o.frames) == 0 {
			o.mu.Unlock()
			return
		}
		batch := o.frames
		o.frames = nil
		o.mu.Unlock()
		for _, frame := range batch {
			o.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := o.conn.Write(frame); err != nil {
				o.mu.Lock()
				o.closed = true
				o.frames = nil
				o.size = 0
				o.mu.Unlock()
				o.conn.Close()
				return
			}
			o.mu.Lock()
			o.size -= len(frame)
			o.mu.Unlock()
		}
	}
}

// close flushes queued frames, then stops the writer.
func (o *outbox) close() {
	o.mu.Lock()
	o.closed = true
	o.cond.Broadcast()
	o.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		o.mu.Lock()
		empty := len(o.frames) == 0 && o.size == 0
		o.mu.Unlock()
		if empty {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
