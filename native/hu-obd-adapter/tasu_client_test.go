package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"
)

// A reconnecting diagnostic client (MotorScope opens a fresh channel after
// every unanswered request) must reuse the TASU session instead of tearing
// it down, and must never receive replies requested by its predecessor.
func TestTASUSessionSurvivesClientSwitch(t *testing.T) {
	var mu sync.Mutex
	var sent [][]byte
	tasu := &tasuSession{frames: make(chan []byte, 32), done: make(chan struct{})}
	tasu.send = func(v map[string]interface{}) error {
		b, _ := hex.DecodeString(v["hex"].(string))
		mu.Lock()
		sent = append(sent, b)
		mu.Unlock()
		return nil
	}
	s := newService(defaults())
	identity, _ := tasuIdentification("WBA12345678901234", 0x10, net.HardwareAddr{2, 0, 0, 0, 0, 1})
	s.resolve = func(context.Context) (gateway, error) {
		return gateway{Backend: "tasu", Address: "tasu", Identification: identity}, nil
	}
	opens := 0
	s.open = func(context.Context, gateway) (vehicle, error) { opens++; return tasu, nil }
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	_, network, _ := net.ParseCIDR("127.0.0.0/8")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.serveTCP(ctx, ln, network)

	request := frame(1, []byte{0xf4, 0x12, 0x19, 0x02, 0xff})
	waitSent := func(n int) {
		deadline := time.Now().Add(2 * time.Second)
		for {
			mu.Lock()
			c := len(sent)
			mu.Unlock()
			if c >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("request %d not forwarded", n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	a := dialFrom(t, "127.0.0.1", ln.Addr().String())
	if e = writeAll(a, request); e != nil {
		t.Fatal(e)
	}
	waitSent(1)
	a.Close()
	deadline := time.Now().Add(2 * time.Second)
	for s.snapshot().Client && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-tasu.done:
		t.Fatal("client disconnect closed the shared TASU session")
	default:
	}
	// The ECU answers the first client's request after it has gone.
	tasu.frames <- frame(1, []byte{0x12, 0xf4, 0x59, 0x02, 0xff, 0xaa})

	b := dialFrom(t, "127.0.0.1", ln.Addr().String())
	defer b.Close()
	if e = writeAll(b, request); e != nil {
		t.Fatal(e)
	}
	waitSent(2)
	fresh := frame(1, []byte{0x12, 0xf4, 0x59, 0x02, 0xff, 0xbb})
	tasu.frames <- fresh
	b.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, e := readFrame(b)
	if e != nil {
		t.Fatal(e)
	}
	if hex.EncodeToString(got) != hex.EncodeToString(fresh) {
		t.Fatalf("stale reply leaked to the next client: %x", got)
	}
	if opens != 2 {
		t.Fatalf("open calls = %d", opens)
	}
	if st, _ := json.Marshal(s.snapshot()); len(st) == 0 {
		t.Fatal("no status")
	}
}
