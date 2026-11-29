package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The OBD Bridge app is started by MainApp with the app's generated SOME/IP
// identity, the same path the owner's working TASU apps use. A standalone
// helper spawned by this root service received TASU verdicts but never a
// sendTasuResponse event on the G21. The app therefore connects to this
// group-restricted socket and executes TASU requests on the service's behalf.
//
// Service -> app, one JSON object per line:
//   {"op":"open","rid":N}  {"op":"frame","rid":N,"hex":...,"reportComplete":bool}  {"op":"close","rid":N}
// App -> service: the helper's protocol messages with "rid" added, and
//   {"type":"hello","rid":0} once per connection. ("sid" is the UDS service
//   ID inside helper trace messages, so the relay uses its own key.)

const relaySocketName = "tasu-relay.sock"

var errRelayClosed = errors.New("TASU app relay closed")

type relayMessage struct {
	RID uint64 `json:"rid"`
	workerMessage
}

type relaySession struct {
	t     *tasuSession
	ready chan bool
}

type tasuRelay struct {
	conn     net.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	sessions map[uint64]*relaySession
	next     uint64
	done     chan struct{}
	once     sync.Once
}

func newTASURelay(c net.Conn) *tasuRelay {
	return &tasuRelay{conn: c, sessions: make(map[uint64]*relaySession), done: make(chan struct{})}
}

func (r *tasuRelay) write(v map[string]interface{}) error {
	select {
	case <-r.done:
		return errRelayClosed
	default:
	}
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if e = writeAll(r.conn, append(b, '\n')); e != nil {
		r.close()
	}
	return e
}

func (r *tasuRelay) open() (*tasuSession, chan bool) {
	r.mu.Lock()
	r.next++
	id := r.next
	t := &tasuSession{frames: make(chan []byte, 32), done: make(chan struct{})}
	ready := make(chan bool, 1)
	r.sessions[id] = &relaySession{t: t, ready: ready}
	r.mu.Unlock()
	t.send = func(v map[string]interface{}) error {
		v["op"] = "frame"
		v["rid"] = id
		return r.write(v)
	}
	t.closer = func() {
		r.mu.Lock()
		_, open := r.sessions[id]
		delete(r.sessions, id)
		r.mu.Unlock()
		if open {
			r.write(map[string]interface{}{"op": "close", "rid": id})
		}
	}
	if e := r.write(map[string]interface{}{"op": "open", "rid": id}); e != nil {
		t.stop(tasuFailure("app_disconnected"))
	}
	return t, ready
}

func (r *tasuRelay) session(id uint64) *relaySession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id]
}

func (r *tasuRelay) close() {
	r.once.Do(func() {
		close(r.done)
		r.conn.Close()
		r.mu.Lock()
		sessions := r.sessions
		r.sessions = make(map[uint64]*relaySession)
		r.mu.Unlock()
		for _, rs := range sessions {
			rs.t.stop(tasuFailure("app_disconnected"))
		}
	})
}

func (s *service) currentRelay() *tasuRelay {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.appRelay
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
		return nil
	default:
		return r
	}
}

func (s *service) serveRelay(ctx context.Context, r *tasuRelay) {
	defer func() {
		r.close()
		s.mu.Lock()
		current := s.appRelay == r
		if current {
			s.appRelay = nil
			s.status.AppRelay = false
			if s.current.Backend == "tasu" {
				s.current = gateway{}
				s.status.Backend = "unverified"
			}
		}
		s.mu.Unlock()
		if current {
			s.record("tasu_app_disconnected")
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			r.close()
		case <-r.done:
		}
	}()
	scan := bufio.NewScanner(r.conn)
	scan.Buffer(make([]byte, 4096), 2*maxFrame+1024)
	for scan.Scan() {
		var m relayMessage
		if json.Unmarshal(scan.Bytes(), &m) != nil {
			return
		}
		if m.RID == 0 {
			continue // hello
		}
		rs := r.session(m.RID)
		if rs == nil {
			continue // late message for a closed session
		}
		if !s.handleWorkerMessage(rs.t, m.workerMessage, rs.ready) {
			r.mu.Lock()
			delete(r.sessions, m.RID)
			r.mu.Unlock()
		}
	}
}

func (s *service) attachRelay(ctx context.Context, c net.Conn) {
	r := newTASURelay(c)
	s.mu.Lock()
	old := s.appRelay
	s.appRelay = r
	s.status.AppRelay = true
	clientActive := s.client != nil
	listening := s.status.Address != "" && s.status.Enabled
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
	s.record("tasu_app_connected")
	go s.serveRelay(ctx, r)
	if clientActive {
		return // never interrupt a running diagnostic session
	}
	// Replace a helper-backed or stale session so the next request uses the app.
	s.closeTASU()
	if listening && s.tasuAllowed() {
		// Opening the app is an explicit user action. Resolve the vehicle
		// identity once now, so phone discovery is answered immediately.
		go func() {
			warm, cancel := context.WithTimeout(ctx, 95*time.Second)
			defer cancel()
			if _, e := s.probe(warm, true); e == nil {
				s.record("route_ready_for_clients")
			}
		}()
	}
}

func (s *service) startTASURelay(ctx context.Context) error {
	path := filepath.Join(filepath.Dir(s.config.ControlSocket), relaySocketName)
	if info, e := os.Lstat(path); e == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("relay path is not a socket")
		}
		if e = os.Remove(path); e != nil {
			return e
		}
	}
	ln, e := net.Listen("unix", path)
	if e != nil {
		return e
	}
	if e = os.Chown(path, 0, s.config.AppGID); e != nil {
		ln.Close()
		return e
	}
	if e = os.Chmod(path, 0660); e != nil {
		ln.Close()
		return e
	}
	go func() { <-ctx.Done(); ln.Close() }()
	go func() {
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			s.attachRelay(ctx, c)
		}
	}()
	return nil
}
