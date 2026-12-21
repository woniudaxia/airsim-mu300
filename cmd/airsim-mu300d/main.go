package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"airsim.local/mu300/internal/audio"
	"airsim.local/mu300/internal/device"
	"airsim.local/mu300/internal/gateway"
	"airsim.local/mu300/internal/pairing"
	"github.com/grandcat/zeroconf"
)

var version = "0.1.0-dev"

type daemon struct {
	adMu          sync.Mutex
	advertisement *zeroconf.Server
	ifname        string
	mu            sync.Mutex
	session       *pairing.Session
	bridge        audio.Bridge
	lan           string
	deviceID      string
	client        *http.Client
	paired        bool
	callMu        sync.Mutex
	gateway       *gateway.Gateway
	settings      managementSettings
	directHosts   map[string]bool
	tunnel        string
}

func main() {
	iface := flag.String("interface", "", "legacy trusted LAN interface override")
	data := flag.String("data", "/mnt/mu300-disk/extra/airsim/data", "persistent private state")
	prepareService := flag.Bool("prepare-service", false, "prepare audio while holding runtime ownership")
	deviceJob := flag.String("device-worker", "", "internal maintenance worker")
	bootDevice := flag.Bool("device-boot", false, "apply saved device preferences")
	manage := flag.String("manage", "", "rpcd management command")
	kernel618 := flag.String("kernel-6-18-67", "", "local SSH only: check or apply the pinned U30 DSP kernel bundle")
	kernel73 := flag.String("kernel-7-3", "", "local SSH only: check or apply a verified U30 kernel bundle")
	monitorPower := flag.Bool("power-monitor", false, "restore and supervise U30 automatic charging")
	monitorUpdates := flag.Bool("update-monitor", false, "periodically check published plugin versions")
	updateWorker := flag.String("update-worker", "", "internal detached upgrade worker")
	runAgent := flag.Bool("run-agent", false, "supervise Agent with MU300 management policy")
	selfTest := flag.Duration("audio-self-test", 0, "explicit no-call DSP self-test, 1s..30s")
	downlinkGain := flag.Int("pcm-downlink-gain-db", 0, "PCM gain heard by AirSIM, 0..12 dB")
	uplinkGain := flag.Int("pcm-uplink-gain-db", 0, "PCM gain heard by the remote party, 0..12 dB")
	trial := flag.Bool("early-media-trial", false, "explicit 10-minute lab window; separately arm one current call for 60s")
	trialArm := flag.Bool("early-media-trial-arm", false, "locally authorize only the current owned outgoing call for receive-only trial")
	trialRevoke := flag.Bool("early-media-trial-revoke", false, "remove the local early-media trial permission")
	flag.Parse()
	if *downlinkGain < 0 || *downlinkGain > 12 || *uplinkGain < 0 || *uplinkGain > 12 {
		log.Fatal("PCM gain must be 0..12 dB in each direction")
	}
	if *kernel618 != "" {
		if *kernel73 != "" {
			log.Fatal("choose one kernel")
		}
		if err := kernelCLI(*kernel618, *data, os.Stdin, os.Stdout, true); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *kernel73 != "" {
		if err := kernel73CLI(*kernel73, *data, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *trialArm || *trialRevoke {
		var err error
		if *trialArm && *trialRevoke {
			log.Fatal("choose arm or revoke")
		}
		if *trialArm {
			err = armEarlyMediaTrial(*data)
		} else {
			err = os.Remove(filepath.Join(*data, "early-media-trial.json"))
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil {
			log.Fatal("early-media trial command failed: ", err)
		}
		log.Print("early-media trial permission updated; no call control or recording performed")
		return
	}
	if *updateWorker != "" {
		if installUpdate(*data, *updateWorker) != nil {
			os.Exit(1)
		}
		return
	}
	if *monitorPower {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		a := deviceAdmin{root: "/", data: *data, run: commandDevice}
		a.monitorPower(ctx)
		return
	}
	if *monitorUpdates {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		updateMonitor(ctx, *data)
		return
	}
	if *prepareService {
		if err := prepareDeviceService(*data); err != nil {
			log.Print("Device preparation could not run; check maintenance or audio state")
			os.Exit(1)
		}
		return
	}
	if *deviceJob != "" {
		deviceWorker(*deviceJob, *data)
		return
	}
	if *bootDevice {
		if err := deviceBoot(*data); err != nil {
			log.Print("Saved device preference could not be applied")
		}
		return
	}
	if *manage != "" {
		json.NewEncoder(os.Stdout).Encode(managementCommand(*manage, *data))
		return
	}
	if *runAgent {
		if e := startManagedAgent(*data); e != nil {
			log.Fatal("managed Agent stopped")
		}
		return
	}
	log.SetFlags(log.LstdFlags | log.LUTC)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if *selfTest != 0 {
		b := &audio.Bridge{}
		if err := b.ConfigureGain(*downlinkGain, *uplinkGain); err != nil {
			log.Fatal(err)
		}
		if e := b.SelfTest(ctx, *selfTest); e != nil {
			log.Fatal(e)
		}
		json.NewEncoder(os.Stdout).Encode(b.Status())
		return
	}
	lock, e := managementLock(*data, false)
	if e != nil {
		log.Fatal(e)
	}
	defer lock.Close()
	settings, e := loadSettings(*data)
	if e != nil {
		log.Fatal(e)
	}
	if *iface != "" {
		settings.Interface = *iface
	}
	if e := settings.validate(); e != nil {
		log.Fatal(e)
	}
	if err := os.MkdirAll(*data, 0700); err != nil {
		log.Fatal(err)
	}
	id, e := identity(filepath.Join(*data, "agent-id"))
	if e != nil {
		log.Fatal(e)
	}
	lan, e := lanAddress(settings.Interface)
	if e != nil {
		log.Fatal(e)
	}
	d := &daemon{lan: lan, ifname: settings.Interface, settings: settings, deviceID: id, client: &http.Client{Timeout: 10 * time.Second}}
	if err := d.bridge.ConfigureGain(*downlinkGain, *uplinkGain); err != nil {
		log.Fatal(err)
	}
	d.gateway, e = gateway.New(filepath.Join(*data, "vowlan-clients.json"), id)
	if e != nil {
		log.Fatal(e)
	}
	d.gateway.SetWatchBackend(gateway.NewMU300WatchBackend())
	d.gateway.SetEarlyMediaBackend(gateway.NewMU300EarlyMediaBackend(d.bridge.OpenEarlyMedia))
	if *trial {
		d.gateway.SetEarlyMediaBackend(gateway.NewMU300EarlyMediaTrialBackend(d.bridge.OpenEarlyMedia, filepath.Join(*data, "early-media-trial.json")))
	}
	lanInterface, e := net.InterfaceByName(settings.Interface)
	if e != nil {
		log.Fatal(e)
	}
	gwAd, e := zeroconf.Register("AirSIM-"+device.Display()+"-"+id[len(id)-8:], "_airsim-vowlan._tcp", "local.", settings.ControlPort,
		[]string{"v=1", "agent_id=" + id, "agent_kind=mu300", "device_name=AirSIM " + device.Display(), "manufacturer=ZTE", "model=" + device.Short(), "host=" + lan, "control_port=" + portText(settings.ControlPort), "pcm_port=" + portText(settings.PCMPort), "caps=control,pcm"}, []net.Interface{*lanInterface})
	if e != nil {
		log.Print("Bonjour unavailable; manual IP pairing remains available")
	} else {
		defer gwAd.Shutdown()
	}
	listener, e := net.Listen("tcp", "127.0.0.1:7580")
	if e != nil {
		log.Fatal(e)
	}
	defer listener.Close()
	var sessions sync.WaitGroup
	acceptedDone := make(chan struct{})
	go func() { <-ctx.Done(); listener.Close() }()
	go func() {
		defer close(acceptedDone)
		for {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			sessions.Add(1)
			go func() { defer sessions.Done(); d.bridge.Handle(ctx, c) }()
		}
	}()
	admin := http.NewServeMux()
	admin.HandleFunc("/status", d.status)
	admin.HandleFunc("/sms/status", d.smsStatus)
	// Internal Agent transport only; never registered on the LAN control mux.
	admin.HandleFunc("/internal/cloud-early-media", d.gateway.ServeCloudEarlyMedia)
	admin.HandleFunc("/internal/watch/revoke-parent", d.gateway.ServeRevokeParent)
	admin.HandleFunc("/pair/clients", d.pairClients)
	admin.HandleFunc("/pair/remove", d.removePairClient)
	admin.HandleFunc("/pair/start", d.startPair)
	admin.HandleFunc("/pair/cancel", d.cancelPair)
	admin.HandleFunc("/number/refresh", d.refreshNumber)
	admin.HandleFunc("/cloud/heartbeat", d.sendHeartbeat)
	admin.HandleFunc("/call/action", d.callAction)
	public := http.NewServeMux()
	public.HandleFunc("/pair/v1/info", d.pairInfo)
	public.HandleFunc("/pair/v1/claim", d.claim)
	hosts, e := directAddresses(settings)
	if e != nil {
		log.Fatal(e)
	}
	if len(hosts) > 1 {
		d.tunnel = hosts[1]
	}
	listeners, e := bindDirectListeners(hosts, settings)
	if e != nil {
		log.Fatal(e)
	}
	defer listeners.close()
	d.directHosts = make(map[string]bool)
	for _, host := range hosts {
		d.directHosts[host] = true
	}
	servers := []*http.Server{{Addr: "127.0.0.1:7581", Handler: admin, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 45 * time.Second, MaxHeaderBytes: 8192}}
	adminServer := servers[0]
	go func() {
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel()
		}
	}()
	for _, endpoint := range listeners.endpoints {
		pairServer := &http.Server{Handler: privatePairing(public), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, MaxHeaderBytes: 8192}
		controlServer := &http.Server{Handler: d.gateway, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 80 * time.Second, MaxHeaderBytes: 8192}
		servers = append(servers, pairServer, controlServer)
		go func() {
			if err := pairServer.Serve(endpoint.pair); err != nil && !errors.Is(err, http.ErrServerClosed) {
				cancel()
			}
		}()
		go func() {
			if err := controlServer.Serve(endpoint.control); err != nil && !errors.Is(err, http.ErrServerClosed) {
				cancel()
			}
		}()
		go func(l net.Listener) {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go d.gateway.ServePCM(ctx, c)
			}
		}(endpoint.pcm)
	}
	go d.notificationLoop(ctx, *data)
	log.Printf(device.Display() + " plugin ready; pairing port %d", settings.PairPort)
	<-ctx.Done()
	d.closePair("")
	for _, s := range servers {
		s.Close()
	}
	listener.Close()
	listeners.close()
	d.gateway.Shutdown()
	<-acceptedDone
	sessions.Wait()
}
func identity(path string) (string, error) {
	if b, e := os.ReadFile(path); e == nil && len(b) > 0 {
		return string(b), nil
	}
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	id := "mu300-" + base64.RawURLEncoding.EncodeToString(b)
	return id, os.WriteFile(path, []byte(id), 0600)
}
func lanAddress(name string) (string, error) {
	i, e := net.InterfaceByName(name)
	if e != nil {
		return "", e
	}
	addrs, e := i.Addrs()
	if e != nil {
		return "", e
	}
	for _, a := range addrs {
		ip, _, _ := net.ParseCIDR(a.String())
		if ip.To4() != nil && ip.IsPrivate() {
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("no private IPv4 on %s", name)
}
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func method(w http.ResponseWriter, r *http.Request, m string) bool {
	if r.Method != m {
		write(w, 405, map[string]string{"error": "method_not_allowed"})
		return false
	}
	return true
}
func (d *daemon) status(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "GET") {
		return
	}
	dev, e := audio.Discover()
	if e == nil {
		e = audio.CheckTools()
	}
	d.mu.Lock()
	var session any
	now := time.Now().UnixMilli()
	if d.session != nil && d.session.Expires > now {
		session = map[string]any{"code": d.session.Code, "expires_at": d.session.Expires, "remaining_ms": d.session.Expires - now}
	}
	paired := d.paired
	d.mu.Unlock()
	d.adMu.Lock()
	bonjour := d.advertisement != nil
	d.adMu.Unlock()
	calls := d.callsSnapshot(r.Context())
	write(w, 200, map[string]any{"product": "AirSIM for " + device.Display(), "version": version, "running": true, "lan_ip": d.lan, "tunnel_ip": d.tunnel, "pairing_port": d.settings.PairPort, "control_port": d.settings.ControlPort, "pcm_port": d.settings.PCMPort, "mode": d.settings.Mode, "bonjour_pairing": session != nil && bonjour, "agent_id": d.deviceID, "pairing": session, "paired_this_boot": paired, "audio": d.bridge.Status(), "gateway": d.gateway.Diagnostics(), "devices": dev, "audio_available": e == nil, "agent": d.agentHealth(), "sim": d.agentGet("/api/status"), "relay": d.agentGet("/api/push/status"), "call_active": !calls.Available || len(calls.Calls) > 0, "calls": calls})
}

func (d *daemon) callActive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8575/api/calls/status", nil)
	resp, err := d.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var state struct {
		Active *json.RawMessage `json:"active"`
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32768)).Decode(&state) == nil && state.Active != nil
}

func (d *daemon) refreshNumber(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	req, _ := http.NewRequestWithContext(r.Context(), "GET", "http://127.0.0.1:8575/api/sim/identity", nil)
	resp, err := d.client.Do(req)
	if err != nil {
		write(w, 502, map[string]string{"error": "无法连接 Agent，请确认服务已启动"})
		return
	}
	defer resp.Body.Close()
	var identity map[string]any
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&identity) != nil {
		write(w, 200, map[string]string{"error": "号码读取失败，请稍后重试"})
		return
	}
	write(w, 200, map[string]any{"ok": true, "phone_number": identity["phone_number"]})
}
func (d *daemon) agentGet(path string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8575"+path, nil)
	resp, e := d.client.Do(req)
	if e != nil {
		return map[string]any{}
	}
	defer resp.Body.Close()
	var data map[string]any
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&data) != nil {
		return map[string]any{}
	}
	// Only return selected status and this SIM's own number; never credentials.
	result := map[string]any{}
	for _, key := range []string{"sim_inserted", "operator", "signal_dbm", "signal_source", "signal_updated_at", "reg_status_text", "phone_number", "phone_number_status", "phone_number_updated_at", "configured", "cloud_enabled", "command_connected", "management_blocked", "call_push_ready", "last_error", "relay_url"} {
		if value, ok := data[key]; ok {
			result[key] = value
		}
	}
	return result
}
func (d *daemon) agentHealth() any {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8575/api/health", nil)
	resp, e := d.client.Do(r)
	if e != nil {
		return map[string]any{"reachable": false}
	}
	defer resp.Body.Close()
	var v map[string]any
	json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&v)
	return map[string]any{"reachable": resp.StatusCode == 200, "runtime_profile": v["runtime_profile"], "version": v["version"], "voice_backend": v["voice_backend"]}
}
func (d *daemon) startPair(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	s, e := pairing.New(time.Now())
	if e != nil {
		write(w, 500, map[string]string{"error": "pairing_creation_failed"})
		return
	}
	d.adMu.Lock()
	var ad *zeroconf.Server
	if i, err := net.InterfaceByName(d.ifname); err == nil {
		ad, _ = zeroconf.RegisterProxy("AirSIM-"+device.Display()+"-"+s.ID[:8], "_airsim-pair._tcp", "local.", d.settings.PairPort, "airsim-"+s.ID[:8], []string{d.lan}, []string{"v=1", "session=" + s.ID, "key=" + s.Public, fmt.Sprintf("expires=%d", s.Expires)}, []net.Interface{*i})
		if ad != nil {
			ad.TTL(30)
		}
	}
	if d.advertisement != nil {
		d.advertisement.Shutdown()
	}
	d.advertisement = ad
	d.mu.Lock()
	d.session = s
	d.mu.Unlock()
	d.adMu.Unlock()
	time.AfterFunc(120*time.Second, func() { d.closePair(s.ID) })
	write(w, 200, map[string]any{"code": s.Code, "expires_at": s.Expires, "host": d.lan, "port": d.settings.PairPort})
}
func (d *daemon) cancelPair(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	d.closePair("")
	write(w, 200, map[string]bool{"ok": true})
}
func (d *daemon) closePair(id string) {
	d.adMu.Lock()
	defer d.adMu.Unlock()
	d.mu.Lock()
	if id != "" && (d.session == nil || d.session.ID != id) {
		d.mu.Unlock()
		return
	}
	d.session = nil
	d.mu.Unlock()
	if d.advertisement != nil {
		d.advertisement.Shutdown()
		d.advertisement = nil
	}
}
func (d *daemon) activeSession() *pairing.Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil || d.session.Expires <= time.Now().UnixMilli() {
		return nil
	}
	return d.session
}
func (d *daemon) pairInfo(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "GET") {
		return
	}
	s := d.activeSession()
	if s == nil {
		write(w, 410, map[string]string{"error": "pairing_expired"})
		return
	}
	write(w, 200, s.Info())
}
func (d *daemon) claim(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	s := d.activeSession()
	if s == nil {
		write(w, 410, map[string]string{"error": "pairing_expired"})
		return
	}
	var claim pairing.Claim
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&claim) != nil {
		write(w, 400, map[string]string{"error": "invalid_claim"})
		return
	}
	plaintext, e := s.Open(claim, time.Now())
	if e != nil {
		write(w, 401, map[string]string{"error": "pairing_auth_failed"})
		return
	}
	defer clear(plaintext)
	// Open consumes an authenticated claim once, including when registration or
	// persistence later fails. Close that window on every exit so a spent code is
	// not advertised as reusable. Never reopen it or replay a registration.
	defer d.closePair(s.ID)
	var reg map[string]any
	if json.Unmarshal(plaintext, &reg) != nil {
		write(w, 400, map[string]string{"error": "invalid_registration"})
		return
	}
	// MU300 does not advertise E2E SMS or persist an SMS encryption key.
	// Never forward one to the strict Agent/Relay schema or acknowledge a key
	// that was not saved (including local-only claims).
	if _, present := reg["e2e_key"]; present {
		write(w, 400, map[string]string{"error": "e2e_sms_unsupported"})
		return
	}
	localSecret, _ := reg["vowlan_secret"].(string)
	if d.gateway == nil {
		pairStorageFailure(w)
		return
	}
	if d.gateway.CheckAdd(localSecret) != nil {
		write(w, 400, map[string]string{"error": "invalid_registration", "message": "Invalid gateway key; request a new pairing code after correcting the registration."})
		return
	}
	result := map[string]any{"configured": true, "local_mode": true}
	pushConfigured := false
	localMode, _ := reg["local_mode"].(bool)
	if localMode {
		if enabled, _ := reg["cloud_enabled"].(bool); enabled {
			write(w, 400, map[string]string{"error": "local_mode_cloud_conflict"})
			return
		}
	} else {
		result = nil
		prepareRegistration(reg, d.deviceID)
		body, _ := json.Marshal(reg)
		defer clear(body)
		req, _ := http.NewRequestWithContext(r.Context(), "POST", "http://127.0.0.1:8575/api/push/register", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, e := d.client.Do(req)
		if e != nil {
			write(w, 502, map[string]string{"error": "agent_unavailable"})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			write(w, 502, map[string]string{"error": "agent_registration_rejected"})
			return
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 32768)).Decode(&result) != nil {
			write(w, 502, map[string]string{"error": "invalid_agent_response"})
			return
		}
		var ok bool
		pushConfigured, ok = result["configured"].(bool)
		if !ok {
			write(w, 502, map[string]string{"error": "invalid_agent_response"})
			return
		}
	}
	if d.gateway.Add(localSecret) != nil {
		pairStorageFailure(w)
		return
	}
	// Agent HTTP 200 acknowledges validation and persistence. Its configured
	// field describes cloud push readiness, which can be false for a valid
	// pairing (disabled cloud, missing relay, or management policy). The phone
	// interprets configured on this endpoint as the pairing acknowledgement.
	// Keep readiness separate; never change the stored cloud preferences.
	result["push_configured"] = pushConfigured
	result["configured"] = true
	result["agent_id"] = d.deviceID
	key, _ := base64.RawURLEncoding.DecodeString(localSecret) // CheckAdd validated 32 bytes.
	defer clear(key)
	result["registration_proof"] = pairing.RegistrationProof(key, s.ID, claim.ClientPublic, d.deviceID, plaintext)
	// The authenticated registration acknowledgement survives unavailable call
	// ports. Route proof is separate and emitted only for a live local route.
	if claim.WantDirect && d.hasDirectRoute(r) {
		result["control_port"] = d.settings.ControlPort
		result["pcm_port"] = d.settings.PCMPort
		result["route_proof"] = gateway.Sign(key, fmt.Sprintf("AIRSIM-DIRECT1\n%s\n%s\n%s\n%d\n%d", s.ID, claim.ClientPublic, d.deviceID, d.settings.ControlPort, d.settings.PCMPort))
	}
	d.mu.Lock()
	d.paired = true
	d.mu.Unlock()
	d.closePair(s.ID)
	write(w, 200, result)
}

func pairStorageFailure(w http.ResponseWriter) {
	write(w, 500, map[string]any{
		"error":               "gateway_key_storage_failed",
		"message":             "Device could not save the pairing. Check writable storage and free space, then request a new pairing code; do not retry the old code.",
		"retry_with_new_code": true,
	})
}

// These fields belong to the phone-side gateway, not the Go Agent's strict
// pushRegistration schema. MU300 has no Android notification-forwarding source.
// Preserve all cloud credentials; never log the decrypted registration.
func prepareRegistration(reg map[string]any, deviceID string) {
	delete(reg, "vowlan_secret")
	delete(reg, "notification_forwarding")
	reg["android_agent_id"] = deviceID
	reg["android_agent_kind"] = "mu300"
	reg["android_device_name"] = "AirSIM " + device.Display()
	reg["android_manufacturer"] = "ZTE"
	reg["android_model"] = device.Short()
}
