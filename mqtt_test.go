package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	sdk "github.com/thingspanel/device-connector-sdk-go"
)

func TestLocalMQTTWire(t *testing.T) {
	bin, e := exec.LookPath("mosquitto")
	if e != nil {
		t.Skip("mosquitto not available")
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	conf := filepath.Join(t.TempDir(), "broker.conf")
	e = os.WriteFile(conf, []byte(fmt.Sprintf("listener %d 127.0.0.1\nallow_anonymous true\npersistence false\n", port)), 0600)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-c", conf)
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, e := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if e == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("isolated broker startup")
		}
		time.Sleep(25 * time.Millisecond)
	}
	broker := "tcp://" + addr
	sub := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("tp819-tq-em-test").SetAutoReconnect(false))
	ct := sub.Connect()
	if !ct.WaitTimeout(3*time.Second) || ct.Error() != nil {
		t.Fatal("subscriber connection")
	}
	defer sub.Disconnect(100)
	got := make(chan string, 16)
	st := sub.Subscribe("devices/#", 1, func(_ mqtt.Client, m mqtt.Message) { got <- m.Topic() + " " + string(m.Payload()) })
	if !st.WaitTimeout(3*time.Second) || st.Error() != nil {
		t.Fatal("subscriber setup")
	}
	f := serveFixture(t)
	h := newHandler(sdk.ConnectorInfo{MQTTBroker: broker, InstanceID: "local-tq-em"}, allowLoop(t))
	defer h.clearBindings()
	for _, profile := range []string{"em2xx-em3xx", "em420"} {
		cfg := settings(t, f, profile)
		s, e := collect(context.Background(), parse(t, cfg), allowLoop(t))
		if e != nil {
			t.Fatal(e)
		}
		cfg["remote_id"] = s.remoteID
		cfg["device_number"] = s.remoteID
		if e = h.OnDeviceAdd(context.Background(), sdk.DeviceAddRequest{DeviceID: profile, AccessToken: "synthetic-" + profile, DeviceConfig: cfg}); e != nil {
			t.Fatal(e)
		}
	}
	seen := map[string]bool{}
	for len(seen) < 4 {
		select {
		case message := <-got:
			if strings.HasPrefix(message, "devices/telemetry ") && strings.Contains(message, `"observed_at"`) {
				if strings.Contains(message, `"power_net_w":-320`) {
					seen["legacy-current"] = true
				}
				if strings.Contains(message, `"power_net_w":500`) {
					seen["em420-current"] = true
				}
			}
			if message == "devices/status/em2xx-em3xx 1" {
				seen["legacy-online"] = true
			}
			if message == "devices/status/em420 1" {
				seen["em420-online"] = true
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("incomplete MQTT wire evidence: %v", seen)
		}
	}
}
