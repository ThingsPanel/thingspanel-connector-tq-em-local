// Isolated synthetic TQ EM2xx/EM3xx and EM420; does not contact real meters.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

const legacy = `{"serial":"0000000123","status":0,"1-0:1.4.0*255":180,"1-0:2.4.0*255":500,"1-0:1.8.0*255":123500,"1-0:2.8.0*255":7100,"1-0:31.4.0*255":0,"1-0:51.4.0*255":1.5,"1-0:71.4.0*255":2,"1-0:32.4.0*255":230,"1-0:52.4.0*255":231,"1-0:72.4.0*255":229,"1-0:14.4.0*255":50,"1-0:13.4.0*255":0.95}`
const modern = `{"active_power_+":900000,"active_power_-":400000,"active_energy_+":123500000,"active_energy_-":7100000,"current_L1":1500,"current_L2":0,"current_L3":2000,"voltage_L1":230000,"voltage_L2":231000,"voltage_L3":229000,"supply_frequency":50,"power_factor":0.95}`

func main() {
	h := http.NewServeMux()
	var mu sync.Mutex
	sessions := map[string]bool{}
	next := 0
	h.HandleFunc("/start.php", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			next++
			id := fmt.Sprintf("synthetic-%d", next)
			sessions[id] = false
			http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: id, Path: "/", HttpOnly: true})
			fmt.Fprint(w, `{"serial":"0000000123","authentication":false}`)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		c, e := r.Cookie("PHPSESSID")
		if e != nil {
			w.WriteHeader(403)
			return
		}
		if _, ok := sessions[c.Value]; !ok {
			w.WriteHeader(403)
			return
		}
		_ = r.ParseForm()
		success := r.Form.Get("login") == "0000000123" && r.Form.Get("password") == "synthetic-legacy-only" && len(r.Form) == 2
		if success {
			sessions[c.Value] = true
		}
		json.NewEncoder(w).Encode(map[string]any{"serial": "0000000123", "authentication": success})
	})
	h.HandleFunc("/mum-webservice/data.php", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(405)
			return
		}
		c, e := r.Cookie("PHPSESSID")
		mu.Lock()
		ok := e == nil && sessions[c.Value]
		mu.Unlock()
		if !ok {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, legacy)
	})
	h.HandleFunc("/api/json/local/values/smart-meter", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer synthetic-modern-only" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"smart-meter":{"status":"STATUS_OK","configuration_id":"synthetic-config-hash","timestamp":{"seconds":%d,"nanos":123456789},"values":%s}}`, time.Now().Unix(), modern)
	})
	log.Fatal(http.ListenAndServe("0.0.0.0:8080", h))
}
