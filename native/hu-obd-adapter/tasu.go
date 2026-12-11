package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed tasu-worker.js
var tasuWorker string

//go:embed tasu-lock.js
var tasuLockWorker string

// One TASU session owns a request/reply stream. Its transport is either the
// OBD Bridge app process (preferred: launched by MainApp with the app's own
// SOME/IP identity) or the legacy standalone helper process.
type tasuSession struct {
	send   func(map[string]interface{}) error
	closer func()
	frames chan []byte
	done   chan struct{}
	mu     sync.Mutex
	closed sync.Once
	err    error
}

var errVINBatchDone = errors.New("functional VIN response window completed")

func installedApp(root string) (string, int, error) {
	entries, e := os.ReadDir(root)
	if e != nil {
		return "", 0, tasuFailure("helper_not_installed")
	}
	var found string
	var uid int
	matched := false
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "oap_") {
			continue
		}
		n, e := strconv.Atoi(strings.TrimPrefix(entry.Name(), "oap_"))
		if e != nil || n < 1000 {
			continue
		}
		p := filepath.Join(root, entry.Name())
		var pkg struct {
			Name string `json:"name"`
		}
		b, e := os.ReadFile(filepath.Join(p, "source", "package.json"))
		if e != nil || json.Unmarshal(b, &pkg) != nil || pkg.Name != "noahg_obdbridge" {
			continue
		}
		matched = true
		cfg := filepath.Join(p, "someipInterfaces", "com_harman_infotainment_systemfunctions_tasu_tasu_InternalTasu.json")
		if _, e = os.Stat(cfg); e != nil {
			continue
		}
		if found != "" {
			return "", 0, tasuFailure("multiple_helpers")
		}
		found = p
		uid = n
	}
	if found == "" {
		if matched {
			return "", 0, tasuFailure("config_missing")
		}
		return "", 0, tasuFailure("helper_not_installed")
	}
	return found, uid, nil
}

func (s *service) openTASU(ctx context.Context) (vehicle, error) {
	if r := s.currentRelay(); r != nil {
		t, ready := r.open()
		return s.awaitTASU(ctx, t, ready, "app")
	}
	// The standalone helper runs outside MainApp's launcher. On the observed
	// G21 it was accepted by TASU but never received a response event, so it
	// is only a fallback while the OBD Bridge app is not running.
	s.record("tasu_app_not_connected")
	return s.openTASUHelper(ctx)
}

func (s *service) awaitTASU(ctx context.Context, t *tasuSession, ready <-chan bool, route string) (vehicle, error) {
	select {
	case <-ready:
		s.mu.Lock()
		s.status.TASURoute = route
		s.mu.Unlock()
		s.record("tasu_" + route + "_ready")
		return t, nil
	case <-t.done:
		t.mu.Lock()
		e := t.err
		t.mu.Unlock()
		return nil, e
	case <-ctx.Done():
		t.Close()
		return nil, ctx.Err()
	case <-time.After(8 * time.Second):
		t.Close()
		return nil, tasuFailure("availability_timeout")
	}
}

// handleWorkerMessage applies one protocol message from either transport.
// It reports false when the session must stop reading.
func (s *service) handleWorkerMessage(t *tasuSession, m workerMessage, ready chan<- bool) bool {
	switch m.Type {
	case "tasu_trace":
		s.observeTASU(m)
		if m.Stage == "subscribed" {
			s.record("tasu_subscribed")
		}
	case "ready":
		select {
		case ready <- true:
		default:
		}
	case "probe_done":
		select {
		case t.frames <- nil:
		case <-t.done:
			return false
		}
	case "frame":
		b, e := hex.DecodeString(m.Hex)
		if e != nil || len(b) < 6 || len(b) > maxFrame+6 || int(binary.BigEndian.Uint32(b)) != len(b)-6 {
			t.stop(errors.New("malformed TASU frame"))
			return false
		}
		select {
		case t.frames <- b:
		case <-t.done:
			return false
		default:
			t.stop(errors.New("TASU response queue exhausted"))
			return false
		}
	case "error":
		code := tasuErrorCode(tasuFailure(m.Code))
		s.record("tasu_error_" + code)
		t.stop(tasuFailure(code))
		return false
	}
	return true
}

func (s *service) openTASUHelper(ctx context.Context) (vehicle, error) {
	root, uid, e := installedApp(s.config.OAPDirectory)
	if e != nil {
		return nil, e
	}
	worker := "const sharedTASU = (function(){const module={exports:{}};\n" + tasuLockWorker + "\nreturn module.exports;})();\n" + tasuWorker
	cmd := exec.CommandContext(ctx, "/usr/bin/node", "-e", worker, root)
	cmd.Dir = filepath.Join(root, "source")
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(root, "data"))
	cmd.Env = append(cmd.Env, "HUOBD_TASU_LOCK_SOCKET="+filepath.Join(filepath.Dir(s.config.ControlSocket), "tasu-lock.sock"))
	if e = workerCredentials(cmd, uid, s.config.AppGID, s.config.OAPDirectory, root); e != nil {
		return nil, e
	}
	in, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	out, e := cmd.StdoutPipe()
	if e != nil {
		in.Close()
		return nil, e
	}
	// Native module output is never exported: it may contain vehicle identity.
	cmd.Stderr = io.Discard
	if e = cmd.Start(); e != nil {
		in.Close()
		out.Close()
		return nil, workerStartFailure(e)
	}
	t := &tasuSession{frames: make(chan []byte, 32), done: make(chan struct{})}
	t.send = func(v map[string]interface{}) error {
		b, _ := json.Marshal(v)
		return writeAll(in, append(b, '\n'))
	}
	t.closer = func() {
		in.Close()
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
	}
	ready := make(chan bool, 1)
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		scan := bufio.NewScanner(out)
		scan.Buffer(make([]byte, 4096), 2*maxFrame+1024)
		for scan.Scan() {
			line := scan.Text()
			if !strings.HasPrefix(line, "HUOBD:") {
				continue
			}
			var m workerMessage
			if json.Unmarshal([]byte(line[6:]), &m) != nil {
				t.stop(errors.New("malformed TASU worker message"))
				return
			}
			if !s.handleWorkerMessage(t, m, ready) {
				return
			}
		}
		t.stop(tasuFailure("worker_exited"))
	}()
	go func() {
		// Consume protocol output before Wait closes its pipe, preserving a
		// specific startup failure emitted immediately before process exit.
		<-outputDone
		cmd.Wait()
		t.stop(tasuFailure("worker_exited"))
	}()
	return s.awaitTASU(ctx, t, ready, "helper")
}

func (t *tasuSession) stop(e error) {
	t.closed.Do(func() {
		t.mu.Lock()
		t.err = e
		close(t.done)
		closer := t.closer
		t.mu.Unlock()
		if closer != nil {
			closer()
		}
	})
}
func (t *tasuSession) Close() error { t.stop(io.EOF); return nil }
func (t *tasuSession) ReadFrame() ([]byte, error) {
	b, e := t.readFrame()
	if e == nil && b == nil {
		return nil, errVINBatchDone
	}
	return b, e
}

func (t *tasuSession) readFrame() ([]byte, error) {
	// Preserve pipe ordering when a worker exits after emitting its final
	// response. A closed done channel must not win over buffered frames.
	select {
	case b := <-t.frames:
		return b, nil
	default:
	}
	select {
	case b := <-t.frames:
		return b, nil
	case <-t.done:
		select {
		case b := <-t.frames:
			return b, nil
		default:
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		return nil, t.err
	}
}

// tasuClient is one diagnostic client's view of the shared TASU session.
// Closing it ends only that client's pumps. The session itself, including
// the app relay's TASU subscription, stays up for the next client, so a
// reconnect is answered at once instead of after a new TASU registration.
type tasuClient struct {
	t    *tasuSession
	done chan struct{}
	once sync.Once
}

// attach flushes frames left over from an earlier client before handing the
// stream to a new one. A late ECU answer can therefore not reach a client
// that never asked for it.
func (t *tasuSession) attach() *tasuClient {
	for {
		select {
		case <-t.frames:
			continue
		default:
		}
		break
	}
	return &tasuClient{t: t, done: make(chan struct{})}
}

func (c *tasuClient) Close() error              { c.once.Do(func() { close(c.done) }); return nil }
func (c *tasuClient) WriteFrame(b []byte) error { return c.t.WriteFrame(b) }
func (c *tasuClient) ReadFrame() ([]byte, error) {
	for {
		select {
		case <-c.done:
			return nil, io.EOF
		default:
		}
		select {
		case b := <-c.t.frames:
			if b == nil {
				continue // private VIN probe marker, not ENET data
			}
			return b, nil
		case <-c.done:
			return nil, io.EOF
		case <-c.t.done:
			select {
			case b := <-c.t.frames:
				if b != nil {
					return b, nil
				}
			default:
			}
			c.t.mu.Lock()
			defer c.t.mu.Unlock()
			if c.t.err == nil {
				return nil, io.EOF
			}
			return nil, c.t.err
		}
	}
}

func (t *tasuSession) WriteVINRequest(target byte) error {
	b := frame(1, []byte{0xf4, target, 0x22, 0xf1, 0x90})
	if target != 0xdf {
		return t.WriteFrame(b)
	}
	return t.write(map[string]interface{}{"hex": hex.EncodeToString(b), "reportComplete": true})
}
func (t *tasuSession) WriteFrame(b []byte) error {
	select {
	case <-t.done:
		return io.ErrClosedPipe
	default:
	}
	if len(b) >= 6 && binary.BigEndian.Uint16(b[4:]) == hsfzAliveCheck {
		return nil
	}
	return t.write(map[string]interface{}{"hex": hex.EncodeToString(b)})
}

func (t *tasuSession) write(v map[string]interface{}) error {
	select {
	case <-t.done:
		return io.ErrClosedPipe
	default:
	}
	if t.send == nil {
		return io.ErrClosedPipe
	}
	return t.send(v)
}
