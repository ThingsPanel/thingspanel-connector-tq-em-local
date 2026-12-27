package main

import (
	"context"
	"encoding/json"
	"fmt"
	sdk "github.com/thingspanel/device-connector-sdk-go"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const legacyFixture = `{"serial":"0000000123","status":0,"1-0:1.4.0*255":180,"1-0:2.4.0*255":500,"1-0:1.8.0*255":123500,"1-0:2.8.0*255":7100,"1-0:31.4.0*255":0,"1-0:51.4.0*255":1.5,"1-0:71.4.0*255":2,"1-0:32.4.0*255":230,"1-0:52.4.0*255":231,"1-0:72.4.0*255":229,"1-0:14.4.0*255":50,"1-0:13.4.0*255":0.95}`
const modernValues = `{"active_power_+":900000,"active_power_-":400000,"active_energy_+":123500000,"active_energy_-":7100000,"current_L1":1500,"current_L2":0,"current_L3":2000,"voltage_L1":230000,"voltage_L2":231000,"voltage_L3":229000,"supply_frequency":50,"power_factor":0.95}`

type fixture struct {
	server                                     *httptest.Server
	fail, expired, badSerial, stale, badStatus atomic.Bool
	logins, writes                             atomic.Int64
	mu                                         sync.Mutex
	sessions                                   map[string]bool
	next                                       int
}

func allowLoop(t *testing.T) []*net.IPNet {
	t.Helper()
	a, e := parseCIDRs("127.0.0.1/32", true)
	if e != nil {
		t.Fatal(e)
	}
	return a
}
func serveFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{sessions: map[string]bool{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.fail.Load() {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if f.expired.Swap(false) {
			f.mu.Lock()
			f.sessions = map[string]bool{}
			f.mu.Unlock()
		}
		switch r.URL.Path {
		case "/start.php":
			serial := "0000000123"
			if f.badSerial.Load() {
				serial = "0000000456"
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.Method == http.MethodGet {
				f.next++
				sid := fmt.Sprintf("session-%d", f.next)
				f.sessions[sid] = false
				http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: sid, Path: "/", HttpOnly: true})
				fmt.Fprintf(w, `{"serial":%q,"authentication":false}`, serial)
				return
			}
			if r.Method != http.MethodPost {
				f.writes.Add(1)
				http.Error(w, "method", 405)
				return
			}
			cookie, e := r.Cookie("PHPSESSID")
			if e != nil {
				http.Error(w, "no session", 403)
				return
			}
			if _, ok := f.sessions[cookie.Value]; !ok {
				http.Error(w, "invalid session", 403)
				return
			}
			_ = r.ParseForm()
			success := r.Form.Get("login") == serial && r.Form.Get("password") == "legacy-fixture-secret" && len(r.Form) == 2
			if success {
				f.sessions[cookie.Value] = true
				f.logins.Add(1)
			}
			fmt.Fprintf(w, `{"serial":%q,"authentication":%t}`, serial, success)
		case "/mum-webservice/data.php":
			if r.Method != http.MethodGet {
				f.writes.Add(1)
				http.Error(w, "method", 405)
				return
			}
			cookie, e := r.Cookie("PHPSESSID")
			f.mu.Lock()
			ok := e == nil && f.sessions[cookie.Value]
			f.mu.Unlock()
			if !ok {
				fmt.Fprint(w, `{"authentication":false}`)
				return
			}
			raw := legacyFixture
			if f.badSerial.Load() {
				raw = strings.Replace(raw, "0000000123", "0000000456", 1)
			}
			if f.badStatus.Load() {
				raw = strings.Replace(raw, `"status":0`, `"status":956`, 1)
			}
			fmt.Fprint(w, raw)
		case "/api/json/local/values/smart-meter", "/api/json/gdr/local/values/smart-meter":
			if r.Method != http.MethodGet {
				f.writes.Add(1)
				http.Error(w, "method", 405)
				return
			}
			if r.Header.Get("Authorization") != "Bearer modern-fixture-token" && r.Header.Get("Authorization") != "Bearer modern-fixture-new" {
				w.WriteHeader(401)
				return
			}
			ts := time.Now().Unix()
			status := "STATUS_OK"
			if f.stale.Load() {
				ts -= 360
			}
			if f.badStatus.Load() {
				status = "STATUS_ERROR"
			}
			fmt.Fprintf(w, `{"smart-meter":{"status":%q,"configuration_id":"fixture-config-hash","timestamp":{"seconds":%d,"nanos":123456789},"values":%s}}`, status, ts, modernValues)
		default:
			f.writes.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}
func settings(t *testing.T, f *fixture, profile string) map[string]any {
	t.Helper()
	u, _ := url.Parse(f.server.URL)
	host, port, e := net.SplitHostPort(u.Host)
	if e != nil {
		t.Fatal(e)
	}
	c := map[string]any{"profile": profile, "host": host, "port": port, "scheme": "http", "timeout_seconds": 5, "interval_seconds": 1}
	if profile == "em420" {
		c["token"] = "modern-fixture-token"
		c["device"] = "local"
	} else {
		c["password"] = "legacy-fixture-secret"
	}
	return c
}
func parse(t *testing.T, m map[string]any) endpointConfig {
	t.Helper()
	c, e := parseConfig(m)
	if e != nil {
		t.Fatal(e)
	}
	return c
}
func getSample(t *testing.T, f *fixture, m map[string]any) sample {
	t.Helper()
	s, e := collect(context.Background(), parse(t, m), allowLoop(t))
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func TestBothModelsAndUnits(t *testing.T) {
	f := serveFixture(t)
	a := getSample(t, f, settings(t, f, "em2xx-em3xx"))
	b := getSample(t, f, settings(t, f, "em420"))
	if a.remoteID == b.remoteID || a.values["power_net_w"] != float64(-320) || b.values["power_net_w"] != float64(500) {
		t.Fatal("net direction or identity")
	}
	for k, want := range map[string]float64{"energy_import_kwh": 123.5, "energy_export_kwh": 7.1, "frequency_hz": 50, "power_factor": .95, "voltage_l1_v": 230} {
		for _, got := range []sample{a, b} {
			n := got.values[k].(float64)
			if n < want-1e-8 || n > want+1e-8 {
				t.Fatalf("unit conversion %s %.6f", k, n)
			}
		}
	}
	if a.values["current_l1_a"] != float64(0) || b.values["current_l2_a"] != float64(0) || b.values["current_l1_a"] != 1.5 {
		t.Fatal("zero or mA scaling")
	}
	if b.observed.Nanosecond() != 123456789 {
		t.Fatal("device timestamp missing nanos")
	}
	m := settings(t, f, "em420")
	m["token"] = "modern-fixture-new"
	if getSample(t, f, m).remoteID != b.remoteID {
		t.Fatal("token rotation changed logical meter identity")
	}
	m["device"] = "gdr/local"
	if getSample(t, f, m).remoteID == b.remoteID {
		t.Fatal("distinct device path collided")
	}
	if f.writes.Load() != 0 {
		t.Fatal("upstream operation outside acquisition")
	}
}
func TestStatusAndMissingField(t *testing.T) {
	f := serveFixture(t)
	l := parse(t, settings(t, f, "em2xx-em3xx"))
	m := parse(t, settings(t, f, "em420"))
	f.badStatus.Store(true)
	for _, c := range []endpointConfig{l, m} {
		if _, e := collect(context.Background(), c, allowLoop(t)); e == nil {
			t.Fatal("bad status accepted")
		}
	}
	f.badStatus.Store(false)
	f.stale.Store(true)
	if _, e := collect(context.Background(), m, allowLoop(t)); e == nil {
		t.Fatal("stale timestamp accepted")
	}
	var raw map[string]json.RawMessage
	json.Unmarshal([]byte(legacyFixture), &raw)
	delete(raw, "1-0:31.4.0*255")
	vals, e := normalize(raw, false)
	if e != nil || vals["current_l1_a"] != nil {
		t.Fatal("optional fields must not become zero")
	}
	delete(raw, "1-0:2.4.0*255")
	if _, e := normalize(raw, false); e == nil {
		t.Fatal("missing required export direction accepted")
	}
	raw["1-0:2.4.0*255"] = json.RawMessage(`"invalid"`)
	if _, e := normalize(raw, false); e == nil {
		t.Fatal("malformed accepted")
	}
}
func TestLegacySessionRecoveryAndIsolation(t *testing.T) {
	f := serveFixture(t)
	c := parse(t, settings(t, f, "em2xx-em3xx"))
	s := newSession(c, allowLoop(t))
	defer s.close()
	a, e := s.collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.collect(context.Background()); e != nil || f.logins.Load() != 1 {
		t.Fatal("valid session not reused")
	}
	f.expired.Store(true)
	b, e := s.collect(context.Background())
	if e != nil || a.remoteID != b.remoteID || f.logins.Load() != 2 {
		t.Fatal("session expiry recovery")
	}
	wrong := c
	wrong.password = "wrong-fixture"
	if _, e := collect(context.Background(), wrong, allowLoop(t)); e == nil || strings.Contains(e.Error(), "wrong-fixture") {
		t.Fatal("cross-session credential leak")
	}
	f.badSerial.Store(true)
	if _, e = s.collect(context.Background()); e == nil {
		t.Fatal("changed serial not rejected while bound")
	}
	if f.writes.Load() != 0 {
		t.Fatal("non-read-operation outside login")
	}
}
func TestAccessLimits(t *testing.T) {
	f := serveFixture(t)
	c := parse(t, settings(t, f, "em420"))
	c.token = "wrong-fixture"
	if _, e := collect(context.Background(), c, allowLoop(t)); e == nil || strings.Contains(e.Error(), "wrong-fixture") {
		t.Fatal("invalid token accepted or leaked")
	}
	c = parse(t, settings(t, f, "em420"))
	deny, _ := parseCIDRs("192.0.2.10/32", true)
	if _, e := collect(context.Background(), c, deny); e == nil {
		t.Fatal("CIDR bypass")
	}
	for _, raw := range []string{"", "0.0.0.0/0", "::/0", "bad"} {
		if _, e := parseCIDRs(raw, true); e == nil {
			t.Fatal("invalid CIDR accepted")
		}
	}
	for _, path := range []string{"../x", "a%2fb", "//x", "x?y", "x y"} {
		m := settings(t, f, "em420")
		m["device"] = path
		if _, e := parseConfig(m); e == nil {
			t.Fatal("unsafe device path accepted")
		}
	}
	var reached atomic.Bool
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer dest.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, dest.URL, 302) }))
	defer redir.Close()
	a := &fixture{server: redir}
	c = parse(t, settings(t, a, "em420"))
	if _, e := collect(context.Background(), c, allowLoop(t)); e == nil || reached.Load() {
		t.Fatal("redirect followed")
	}
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted TLS accepted") }))
	defer tls.Close()
	a.server = tls
	m := settings(t, a, "em420")
	m["scheme"] = "https"
	if _, e := collect(context.Background(), parse(t, m), allowLoop(t)); e == nil {
		t.Fatal("untrusted TLS accepted")
	}
}
func TestSDKDiscoveryAndForm(t *testing.T) {
	f := serveFixture(t)
	h := newHandler(sdk.ConnectorInfo{}, allowLoop(t))
	server := httptest.NewServer(sdk.NewServer(sdk.ConnectorInfo{ServiceIdentifier: "tq-em-local", InstanceID: "test"}, h))
	defer server.Close()
	get := func(path string) string {
		r, e := http.Get(server.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		b, e := io.ReadAll(r.Body)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	if !strings.Contains(get("/health"), "ok") || !strings.Contains(get("/api/v1/form/config"), "em420") || !strings.Contains(get("/api/v1/form/config?form_type=CFG"), "device_number") {
		t.Fatal("SDK form")
	}
	for _, profile := range []string{"em2xx-em3xx", "em420"} {
		v := marshal(settings(t, f, profile))
		d, e := h.ListDevices(context.Background(), sdk.DeviceListRequest{Voucher: v, Page: 1})
		if e != nil || len(d.List) != 1 {
			t.Fatalf("discovery %v", e)
		}
		dev := d.List[0]
		var p map[string]string
		if json.Unmarshal([]byte(dev.ProtocolConfig), &p) != nil || p["device_number"] != dev.DeviceNumber || p["remote_id"] != dev.DeviceNumber || len(p) != 2 {
			t.Fatal("external ID missing")
		}
		path := "/api/v1/plugin/device/list?voucher=" + url.QueryEscape(v)
		s := get(path + "&page=1")
		if !strings.Contains(s, dev.DeviceNumber) || strings.Contains(s, "legacy-fixture-secret") || strings.Contains(s, "modern-fixture-token") || strings.Contains(s, "0000000123") {
			t.Fatal("credential or serial leaked")
		}
		if strings.Contains(get(path+"&page=2"), "device_name") {
			t.Fatal("pagination")
		}
	}
	r, e := http.Post(server.URL+"/api/v1/device/command", "application/json", strings.NewReader(`{"device_id":"test","command":{"enable":true}}`))
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	if r.StatusCode < 300 {
		t.Fatal("control accepted")
	}
}

type lifecycleEvent struct {
	id, token string
	sample    *sample
}

func waitEvent(t *testing.T, events <-chan lifecycleEvent, match func(lifecycleEvent) bool) {
	t.Helper()
	tm := time.NewTimer(8 * time.Second)
	defer tm.Stop()
	for {
		select {
		case ev := <-events:
			if match(ev) {
				return
			}
		case <-tm.C:
			t.Fatal("missing lifecycle event")
			return
		}
	}
}
func TestMockPlatformLifecycle(t *testing.T) {
	f := serveFixture(t)
	a := settings(t, f, "em2xx-em3xx")
	b := settings(t, f, "em420")
	sa := getSample(t, f, a)
	sb := getSample(t, f, b)
	var mu sync.Mutex
	present := true
	tokenA := "device-A"
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer runtime-only" || r.URL.Path != "/api/v1/plugin/service/access/list" {
			w.WriteHeader(403)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		accesses := []map[string]any{}
		for _, d := range []struct {
			cfg               map[string]any
			remote, id, token string
		}{{a, sa.remoteID, "legacy-bound", tokenA}, {b, sb.remoteID, "modern-bound", "device-B"}} {
			devices := []map[string]any{}
			if present {
				devices = append(devices, map[string]any{"id": d.id, "device_number": "svc-" + d.id, "protocol_config": map[string]any{"remote_id": d.remote, "device_number": d.remote, "host": "169.254.169.254", "password": "bad"}, "voucher": map[string]any{"username": d.token}})
			}
			accesses = append(accesses, map[string]any{"voucher": d.cfg, "devices": devices})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": accesses})
	}))
	defer platform.Close()
	info := sdk.ConnectorInfo{ServiceIdentifier: "tq-em-local", RuntimeToken: "runtime-only", BackendURL: platform.URL}
	h := newHandler(info, allowLoop(t))
	defer h.clearBindings()
	events := make(chan lifecycleEvent, 64)
	h.sink = func(id, token string, s *sample) error { events <- lifecycleEvent{id, token, s}; return nil }
	client := sdk.NewPlatformClient(info, nil)
	reconcile := func() {
		if e := reconcileOnce(context.Background(), client, h); e != nil {
			t.Fatal(e)
		}
	}
	reconcile()
	bound, _ := h.snapshot()
	if value(bound["legacy-bound"], "device_number") != sa.remoteID || value(bound["legacy-bound"], "platform_device_number") != "svc-legacy-bound" || value(bound["legacy-bound"], "password") != "legacy-fixture-secret" {
		t.Fatal("identity or credential overwritten")
	}
	online := func(id, token string) func(lifecycleEvent) bool {
		return func(x lifecycleEvent) bool { return x.id == id && x.token == token && x.sample != nil }
	}
	waitEvent(t, events, online("legacy-bound", "device-A"))
	waitEvent(t, events, online("modern-bound", "device-B"))
	f.fail.Store(true)
	waitEvent(t, events, func(x lifecycleEvent) bool { return x.id == "legacy-bound" && x.sample == nil })
	f.fail.Store(false)
	waitEvent(t, events, online("legacy-bound", "device-A"))
	mu.Lock()
	tokenA = "device-C"
	mu.Unlock()
	reconcile()
	waitEvent(t, events, online("legacy-bound", "device-C"))
	mu.Lock()
	present = false
	mu.Unlock()
	reconcile()
	if x, _ := h.snapshot(); len(x) != 0 {
		t.Fatal("binding left")
	}
	for len(events) > 0 {
		<-events
	}
	select {
	case <-events:
		t.Fatal("publish after unbind")
	case <-time.After(250 * time.Millisecond):
	}
}
