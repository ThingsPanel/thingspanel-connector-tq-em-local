package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type endpointConfig struct {
	profile, scheme, host, addr, password, token, device string
	port                                                 int
	timeout, interval                                    time.Duration
}

func numeric(m map[string]any, k string, def, min, max int) (int, error) {
	raw, ok := m[k]
	if !ok || raw == nil || raw == "" {
		return def, nil
	}
	var n int
	switch x := raw.(type) {
	case float64:
		n = int(x)
		if float64(n) != x {
			return 0, fmt.Errorf("%s must be integer", k)
		}
	case int:
		n = x
	case string:
		var err error
		n, err = strconv.Atoi(x)
		if err != nil {
			return 0, fmt.Errorf("%s must be integer", k)
		}
	default:
		return 0, fmt.Errorf("%s must be integer", k)
	}
	if n < min || n > max {
		return 0, fmt.Errorf("%s outside range", k)
	}
	return n, nil
}
func parseCIDRs(raw string, managed bool) ([]*net.IPNet, error) {
	if strings.TrimSpace(raw) == "" {
		if managed {
			return nil, errors.New("TQ_EM_ALLOWED_CIDRS required in managed mode")
		}
		raw = "127.0.0.0/8,::1/128"
	}
	var out []*net.IPNet
	for _, item := range strings.Split(raw, ",") {
		_, n, e := net.ParseCIDR(strings.TrimSpace(item))
		if e != nil {
			return nil, errors.New("invalid TQ_EM_ALLOWED_CIDRS")
		}
		ones, _ := n.Mask.Size()
		if ones == 0 {
			return nil, errors.New("allowlist /0 forbidden")
		}
		out = append(out, n)
	}
	return out, nil
}
func permitted(ip net.IP, allow []*net.IPNet) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, n := range allow {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
func dialAllowed(ctx context.Context, network, address string, allow []*net.IPNet) (net.Conn, error) {
	host, port, e := net.SplitHostPort(address)
	if e != nil {
		return nil, errors.New("invalid upstream address")
	}
	ips, e := net.DefaultResolver.LookupIPAddr(ctx, host)
	if e != nil || len(ips) == 0 {
		return nil, errors.New("upstream DNS failed")
	}
	// Reject mixed DNS response rather than choosing a possibly unsafe endpoint.
	for _, ip := range ips {
		if !permitted(ip.IP, allow) {
			return nil, errors.New("upstream address outside operator allowlist")
		}
	}
	d := net.Dialer{}
	var last error
	for _, ip := range ips {
		conn, e := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if e == nil {
			return conn, nil
		}
		last = e
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	_ = last
	return nil, errors.New("upstream connection failed")
}

const maxFrame = 1024 * 1024

var idSegment = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func parseConfig(v map[string]any) (endpointConfig, error) {
	c := endpointConfig{profile: value(v, "profile"), scheme: strings.ToLower(value(v, "scheme")), host: strings.ToLower(strings.Trim(value(v, "host"), "[]")), device: value(v, "device")}
	if c.profile != "em2xx-em3xx" && c.profile != "em420" {
		return c, errors.New("invalid TQ meter profile")
	}
	if c.scheme == "" {
		c.scheme = "http"
	}
	if c.scheme != "http" && c.scheme != "https" {
		return c, errors.New("invalid scheme")
	}
	rawHost, _ := v["host"].(string)
	if c.host == "" || strings.ContainsAny(rawHost, "\r\n\t\x00") || strings.ContainsAny(c.host, "/\\@?#% ") || (strings.Contains(c.host, ":") && net.ParseIP(c.host) == nil) {
		return c, errors.New("host must be hostname or IP")
	}
	port := 80
	if c.scheme == "https" {
		port = 443
	}
	var e error
	c.port, e = numeric(v, "port", port, 1, 65535)
	if e != nil {
		return c, e
	}
	timeout, e := numeric(v, "timeout_seconds", 10, 1, 30)
	if e != nil {
		return c, e
	}
	interval, e := numeric(v, "interval_seconds", 10, 1, 3600)
	if e != nil {
		return c, e
	}
	c.timeout = time.Duration(timeout) * time.Second
	c.interval = time.Duration(interval) * time.Second
	c.addr = net.JoinHostPort(c.host, strconv.Itoa(c.port))
	c.password, _ = v["password"].(string)
	c.token, _ = v["token"].(string)
	if len(c.password) > 1024 || strings.ContainsAny(c.password, "\r\n\x00") || len(c.token) > 4096 || strings.ContainsAny(c.token, "\r\n\t \x00") {
		return c, errors.New("invalid credentials")
	}
	if c.profile == "em420" {
		if c.token == "" {
			return c, errors.New("EM420 access token required")
		}
		if c.device == "" {
			c.device = "local"
		}
		parts := strings.Split(c.device, "/")
		if len(parts) > 4 {
			return c, errors.New("invalid EM420 device path")
		}
		for _, part := range parts {
			if !idSegment.MatchString(part) {
				return c, errors.New("invalid EM420 device path")
			}
		}
	} else {
		c.device = ""
		c.token = ""
	}
	return c, nil
}

type sample struct {
	remoteID string
	values   map[string]any
	observed time.Time
}
type meterSession struct {
	cfg       endpointConfig
	client    *http.Client
	transport *http.Transport
	serial    string
}

func newSession(c endpointConfig, allow []*net.IPNet) *meterSession {
	tr := &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) { return dialAllowed(ctx, n, a, allow) }, TLSHandshakeTimeout: c.timeout, MaxIdleConns: 2, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second}
	jar, _ := cookiejar.New(nil)
	return &meterSession{cfg: c, transport: tr, client: &http.Client{Transport: tr, Jar: jar, Timeout: c.timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (s *meterSession) close() { s.transport.CloseIdleConnections() }
func (s *meterSession) reset() {
	s.serial = ""
	s.client.Jar, _ = cookiejar.New(nil)
	s.transport.CloseIdleConnections()
}

var errAuth = errors.New("upstream authentication rejected")

func (s *meterSession) request(ctx context.Context, method, path string, form url.Values) (map[string]json.RawMessage, error) {
	// Fixed protocol endpoints only. No caller-controlled query or path except sanitized EM420 segments.
	u := url.URL{Scheme: s.cfg.scheme, Host: s.cfg.addr, Path: path}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, u.String(), body)
	if e != nil {
		return nil, errors.New("invalid upstream request")
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if s.cfg.profile == "em420" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.token)
	}
	r, e := s.client.Do(req)
	if e != nil {
		return nil, errors.New("upstream request failed")
	}
	defer r.Body.Close()
	if r.StatusCode == 401 || r.StatusCode == 403 {
		return nil, errAuth
	}
	if r.StatusCode != 200 {
		return nil, errors.New("upstream response rejected")
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, maxFrame+1))
	if e != nil || len(b) > maxFrame {
		return nil, errors.New("upstream response too large or truncated")
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(b, &data) != nil || data == nil {
		return nil, errors.New("invalid upstream JSON")
	}
	return data, nil
}
func getSerial(m map[string]json.RawMessage) string {
	raw, ok := m["serial"]
	if !ok {
		return ""
	}
	var serial string
	if json.Unmarshal(raw, &serial) != nil {
		// Some older firmware encodes the serial as a JSON integer. Preserve exact digits.
		serial = string(raw)
		for _, c := range serial {
			if c < '0' || c > '9' {
				return ""
			}
		}
	}
	if !idSegment.MatchString(serial) {
		return ""
	}
	return serial
}
func (s *meterSession) login(ctx context.Context) error {
	s.reset()
	data, e := s.request(ctx, http.MethodGet, "/start.php", nil)
	if e != nil {
		return e
	}
	serial := getSerial(data)
	if serial == "" {
		return errors.New("legacy serial missing")
	}
	data, e = s.request(ctx, http.MethodPost, "/start.php", url.Values{"login": {serial}, "password": {s.cfg.password}})
	if e != nil {
		return e
	}
	var ok bool
	if json.Unmarshal(data["authentication"], &ok) != nil || !ok || getSerial(data) != serial {
		return errAuth
	}
	// Require device-supplied session cookie before reading.
	u := url.URL{Scheme: s.cfg.scheme, Host: s.cfg.addr, Path: "/mum-webservice/data.php"}
	if len(s.client.Jar.Cookies(&u)) == 0 {
		return errAuth
	}
	s.serial = serial
	return nil
}
func digestIdentity(kind, identity string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + identity))
	return "tqem-" + hex.EncodeToString(sum[:16])
}
func num(m map[string]json.RawMessage, k string, required bool) (float64, bool, error) {
	raw, ok := m[k]
	if !ok || string(raw) == "null" {
		if required {
			return 0, false, errors.New("required meter field missing")
		}
		return 0, false, nil
	}
	var v float64
	if json.Unmarshal(raw, &v) != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false, errors.New("invalid meter number")
	}
	return v, true, nil
}

type mapping struct {
	legacy, modern, key      string
	scaleLegacy, scaleModern float64
	required, nonnegative    bool
}

var meterFields = []mapping{
	{"1-0:1.4.0*255", "active_power_+", "power_import_w", 1, .001, true, true},
	{"1-0:2.4.0*255", "active_power_-", "power_export_w", 1, .001, true, true},
	{"1-0:1.8.0*255", "active_energy_+", "energy_import_kwh", .001, .000001, true, true},
	{"1-0:2.8.0*255", "active_energy_-", "energy_export_kwh", .001, .000001, false, true},
	{"1-0:31.4.0*255", "current_L1", "current_l1_a", 1, .001, false, true},
	{"1-0:51.4.0*255", "current_L2", "current_l2_a", 1, .001, false, true},
	{"1-0:71.4.0*255", "current_L3", "current_l3_a", 1, .001, false, true},
	{"1-0:32.4.0*255", "voltage_L1", "voltage_l1_v", 1, .001, false, true},
	{"1-0:52.4.0*255", "voltage_L2", "voltage_l2_v", 1, .001, false, true},
	{"1-0:72.4.0*255", "voltage_L3", "voltage_l3_v", 1, .001, false, true},
	{"1-0:14.4.0*255", "supply_frequency", "frequency_hz", 1, 1, false, true},
	{"1-0:13.4.0*255", "power_factor", "power_factor", 1, 1, false, false},
}

func normalize(m map[string]json.RawMessage, modern bool) (map[string]any, error) {
	out := map[string]any{}
	for _, f := range meterFields {
		key, scale := f.legacy, f.scaleLegacy
		if modern {
			key, scale = f.modern, f.scaleModern
		}
		n, ok, e := num(m, key, f.required)
		if e != nil {
			return nil, e
		}
		if !ok {
			continue
		}
		n *= scale
		if math.IsInf(n, 0) || (f.nonnegative && n < 0) || (f.key == "power_factor" && math.Abs(n) > 1) {
			return nil, errors.New("meter field outside documented range")
		}
		out[f.key] = n
	}
	out["power_net_w"] = out["power_import_w"].(float64) - out["power_export_w"].(float64)
	return out, nil
}
func (s *meterSession) legacy(ctx context.Context) (sample, error) {
	if s.serial == "" {
		if e := s.login(ctx); e != nil {
			return sample{}, e
		}
	}
	data, e := s.request(ctx, http.MethodGet, "/mum-webservice/data.php", nil)
	if e == nil && getSerial(data) == "" {
		var authenticated bool
		if json.Unmarshal(data["authentication"], &authenticated) == nil && !authenticated {
			e = errAuth
		}
		// Some firmware returns a serial-less object upon session expiry.
		if _, exists := data["1-0:1.4.0*255"]; !exists {
			e = errAuth
		}
	}
	if errors.Is(e, errAuth) {
		// One bounded reauthentication; no persistent retry loop on an invalid password.
		if e = s.login(ctx); e != nil {
			return sample{}, e
		}
		data, e = s.request(ctx, http.MethodGet, "/mum-webservice/data.php", nil)
	}
	if e != nil {
		return sample{}, e
	}
	if getSerial(data) != s.serial {
		s.reset()
		return sample{}, errors.New("meter serial mismatch")
	}
	status, _, e := num(data, "status", true)
	if e != nil || status != 0 {
		return sample{}, errors.New("legacy meter data status not OK")
	}
	vals, e := normalize(data, false)
	if e != nil {
		return sample{}, e
	}
	return sample{digestIdentity("legacy", s.serial), vals, time.Now().UTC()}, nil
}
func (s *meterSession) modern(ctx context.Context) (sample, error) {
	data, e := s.request(ctx, http.MethodGet, "/api/json/"+s.cfg.device+"/values/smart-meter", nil)
	if e != nil {
		return sample{}, e
	}
	var meter struct {
		Status          string `json:"status"`
		ConfigurationID string `json:"configuration_id"`
		Timestamp       struct {
			Seconds int64 `json:"seconds"`
			Nanos   int64 `json:"nanos"`
		} `json:"timestamp"`
		Values map[string]json.RawMessage `json:"values"`
	}
	if json.Unmarshal(data["smart-meter"], &meter) != nil || meter.Status != "STATUS_OK" || meter.Values == nil || meter.ConfigurationID == "" || len(meter.ConfigurationID) > 256 {
		return sample{}, errors.New("EM420 status/shape not valid")
	}
	if meter.Timestamp.Seconds <= 0 || meter.Timestamp.Nanos < 0 || meter.Timestamp.Nanos >= 1e9 {
		return sample{}, errors.New("invalid EM420 timestamp")
	}
	observed := time.Unix(meter.Timestamp.Seconds, meter.Timestamp.Nanos).UTC()
	age := time.Since(observed)
	if age > 5*time.Minute || age < -time.Minute {
		return sample{}, errors.New("EM420 timestamp outside live data window")
	}
	vals, e := normalize(meter.Values, true)
	if e != nil {
		return sample{}, e
	}
	// configuration_id is a hash of the current config, NOT a serial. Use logical endpoint and device path; token rotation does not alter identity.
	return sample{digestIdentity("em420", s.cfg.scheme+"://"+s.cfg.addr+"/"+s.cfg.device), vals, observed}, nil
}
func (s *meterSession) collect(ctx context.Context) (sample, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
	defer cancel()
	if s.cfg.profile == "em420" {
		return s.modern(ctx)
	}
	return s.legacy(ctx)
}
func collect(ctx context.Context, c endpointConfig, allow []*net.IPNet) (sample, error) {
	s := newSession(c, allow)
	defer s.close()
	return s.collect(ctx)
}
