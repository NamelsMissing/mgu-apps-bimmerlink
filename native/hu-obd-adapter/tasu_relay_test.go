package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// fakeApp plays the OBD Bridge app on the relay socket: it answers "open"
// with readiness and functional VIN reads with one ECU reply plus completion.
type fakeApp struct {
	conn   net.Conn
	opened chan uint64
	closed chan uint64
	frames chan string
}

func startFakeApp(t *testing.T, c net.Conn, vin string) *fakeApp {
	a := &fakeApp{conn: c, opened: make(chan uint64, 8), closed: make(chan uint64, 8), frames: make(chan string, 8)}
	send := func(v map[string]interface{}) {
		b, _ := json.Marshal(v)
		c.Write(append(b, '\n'))
	}
	go func() {
		send(map[string]interface{}{"type": "hello", "rid": 0})
		scan := bufio.NewScanner(c)
		for scan.Scan() {
			var m struct {
				Op             string `json:"op"`
				RID            uint64 `json:"rid"`
				Hex            string `json:"hex"`
				ReportComplete bool   `json:"reportComplete"`
			}
			if json.Unmarshal(scan.Bytes(), &m) != nil {
				t.Error("malformed relay line")
				return
			}
			switch m.Op {
			case "open":
				a.opened <- m.RID
				send(map[string]interface{}{"rid": m.RID, "type": "tasu_trace", "stage": "subscribed"})
				send(map[string]interface{}{"rid": m.RID, "type": "ready"})
			case "close":
				a.closed <- m.RID
			case "frame":
				a.frames <- m.Hex
				req, _ := hex.DecodeString(m.Hex)
				ack := frame(2, req[6:])
				send(map[string]interface{}{"rid": m.RID, "type": "frame", "hex": hex.EncodeToString(ack)})
				if len(req) == 11 && req[8] == 0x22 && req[9] == 0xf1 && req[10] == 0x90 {
					reply := frame(1, append([]byte{0x12, req[6], 0x62, 0xf1, 0x90}, []byte(vin)...))
					send(map[string]interface{}{"rid": m.RID, "type": "frame", "hex": hex.EncodeToString(reply)})
					if m.ReportComplete {
						send(map[string]interface{}{"rid": m.RID, "type": "probe_done"})
					}
				}
			}
		}
	}()
	return a
}

func TestAppRelayCarriesTASUVINRead(t *testing.T) {
	s := newService(defaults())
	s.hotspotMAC = func() (net.HardwareAddr, error) { return net.HardwareAddr{2, 0, 0, 0, 0, 1}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, app := net.Pipe()
	defer app.Close()
	a := startFakeApp(t, app, "WBA12345678901234")
	s.attachRelay(ctx, svc)
	if !s.snapshot().AppRelay {
		t.Fatal("app relay not reported")
	}
	g, e := s.discoverTASU(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if vin := tasuGatewayVIN(g); vin != "WBA12345678901234" {
		t.Fatal("VIN not read through app relay", vin)
	}
	if st := s.snapshot(); st.TASURoute != "app" || st.TASU != "ready" {
		t.Fatal("route not reported as app", st.TASURoute, st.TASU)
	}
	select {
	case <-a.opened:
	case <-time.After(time.Second):
		t.Fatal("no session opened on the app")
	}
	select {
	case h := <-a.frames:
		if h != hex.EncodeToString(frame(1, []byte{0xf4, 0xdf, 0x22, 0xf1, 0x90})) {
			t.Fatal("unexpected first request", h)
		}
	case <-time.After(time.Second):
		t.Fatal("VIN request not relayed")
	}
}

func TestTASUIdentityStaysCachedUntilRelayCloses(t *testing.T) {
	s := newService(defaults())
	s.hotspotMAC = func() (net.HardwareAddr, error) { return net.HardwareAddr{2, 0, 0, 0, 0, 1}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, app := net.Pipe()
	startFakeApp(t, app, "WBA12345678901234")
	s.attachRelay(ctx, svc)
	var calls atomic.Int32
	s.resolve = func(c context.Context) (gateway, error) { calls.Add(1); return s.discoverTASU(c) }
	if _, e := s.probe(ctx, false); e != nil {
		t.Fatal(e)
	}
	s.mu.Lock()
	s.gatewayAt = time.Now().Add(-10 * time.Minute)
	s.mu.Unlock()
	if _, ok := s.cachedGateway(); !ok {
		t.Fatal("validated TASU identity expired after 30 seconds")
	}
	if _, e := s.probe(ctx, false); e != nil || calls.Load() != 1 {
		t.Fatal("cached identity re-resolved", calls.Load(), e)
	}
	app.Close()
	deadline := time.Now().Add(time.Second)
	for s.snapshot().AppRelay {
		if time.Now().After(deadline) {
			t.Fatal("relay disconnect not noticed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := s.cachedGateway(); ok {
		t.Fatal("identity survived app relay disconnect")
	}
}

func TestRelayDisconnectStopsSession(t *testing.T) {
	s := newService(defaults())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, app := net.Pipe()
	startFakeApp(t, app, "WBA12345678901234")
	s.attachRelay(ctx, svc)
	v, e := s.ensureTASU(ctx)
	if e != nil {
		t.Fatal(e)
	}
	app.Close()
	if _, e = v.ReadFrame(); tasuErrorCode(e) != "app_disconnected" {
		t.Fatal("session not stopped by app disconnect", e)
	}
}

func TestOpenTASUWithoutAppFallsBackToHelper(t *testing.T) {
	c := defaults()
	c.OAPDirectory = t.TempDir()
	s := newService(c)
	_, e := s.openTASU(context.Background())
	if tasuErrorCode(e) != "helper_not_installed" {
		t.Fatal("helper fallback not attempted", e)
	}
	found := false
	for _, ev := range s.events {
		found = found || ev.Code == "tasu_app_not_connected"
	}
	if !found {
		t.Fatal("missing app hint event")
	}
}

func TestVirtualGatewayAnswersTCPIdentification(t *testing.T) {
	s := newService(defaults())
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	s.hotspotMAC = func() (net.HardwareAddr, error) { return mac, nil }
	client, server := net.Pipe()
	_, upstream := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- s.relay(context.Background(), server, gatewaySession{upstream}, "WBA12345678901234") }()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, e := client.Write(frame(0x11, nil)); e != nil {
		t.Fatal(e)
	}
	got, e := readFrame(client)
	if e != nil {
		t.Fatal(e)
	}
	want, _ := tasuIdentification("WBA12345678901234", tasuGatewayAddress, mac)
	if string(got) != string(want) {
		t.Fatal("identification mismatch")
	}
}

func TestDiscoveryRequestForms(t *testing.T) {
	for _, b := range [][]byte{discoveryProbe, frame(0x11, []byte{0, 0})} {
		if !isDiscoveryRequest(b) {
			t.Fatal("discovery rejected", b)
		}
	}
	for _, b := range [][]byte{nil, {0, 0, 0, 0, 0, 0x12}, {0, 0, 0, 5, 0, 0x11}, frame(0x11, make([]byte, 80))} {
		if isDiscoveryRequest(b) {
			t.Fatal("invalid discovery accepted", b)
		}
	}
}

// Discovery must keep reading while a slow route check runs, and answer the
// client once the identity is known.
func TestDiscoveryDoesNotBlockDuringRouteCheck(t *testing.T) {
	s := newService(defaults())
	s.firewall = nil
	ident, _ := tasuIdentification("WBA12345678901234", 0x10, net.HardwareAddr{2, 0, 0, 0, 0, 1})
	release := make(chan struct{})
	var calls atomic.Int32
	s.resolve = func(context.Context) (gateway, error) {
		calls.Add(1)
		<-release
		return gateway{Address: "tasu", Backend: "tasu", Identification: ident}, nil
	}
	pc, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, network, _ := net.ParseCIDR("127.0.0.0/8")
	go s.serveDiscovery(ctx, pc, network)
	client, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer client.Close()
	for i := 0; i < 3; i++ {
		client.WriteTo(discoveryProbe, pc.LocalAddr())
	}
	deadline := time.Now().Add(time.Second)
	for s.snapshot().DiscoveryRequests < 3 {
		if time.Now().After(deadline) {
			t.Fatal("discovery loop blocked by route check")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 128)
	n, _, e := client.ReadFrom(buf)
	if e != nil || string(buf[:n]) != string(ident) {
		t.Fatal("no identification reply", e)
	}
	if calls.Load() != 1 {
		t.Fatal("route resolved more than once", calls.Load())
	}
	// Further discovery is answered from the cached identity.
	client.WriteTo(discoveryProbe, pc.LocalAddr())
	if n, _, e = client.ReadFrom(buf); e != nil || string(buf[:n]) != string(ident) {
		t.Fatal("cached identity not answered", e)
	}
}

// Helper trace messages carry the UDS service ID in "sid". The relay key must
// not collide with it, or request traces are dropped or misrouted.
func TestRelayKeepsServiceIDInTraces(t *testing.T) {
	s := newService(defaults())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, app := net.Pipe()
	a := startFakeApp(t, app, "WBA12345678901234")
	s.attachRelay(ctx, svc)
	if _, e := s.ensureTASU(ctx); e != nil {
		t.Fatal(e)
	}
	rid := <-a.opened
	b, _ := json.Marshal(map[string]interface{}{"rid": rid, "type": "tasu_trace", "stage": "request", "target": 0x12, "sid": 0x22})
	app.Write(append(b, '\n'))
	b, _ = json.Marshal(map[string]interface{}{"rid": rid, "type": "tasu_trace", "stage": "transport_rejected", "target": 0x63, "sid": 0x22})
	app.Write(append(b, '\n'))
	deadline := time.Now().Add(time.Second)
	for {
		tr := s.snapshot().TASUTrace
		if tr.Requests == 1 && tr.Service == "0x22" && tr.Target == "0x12" && tr.TransportRejected == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("trace not observed: %+v", tr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
