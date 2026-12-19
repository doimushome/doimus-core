//go:build linux

// doimus-provision is a WiFi AP provisioning server that runs on first boot.
//
// Flow:
//  1. Ensure the wireless driver is loaded and wlan0 exists.
//  2. If the provision sentinel exists (the join was already verified on a
//     previous boot by doimus-wifi.sh), exit — the normal boot path
//     (doimus-wifi.service + doimus-docker.service) takes over.
//  3. Bring up a WiFi access point (SSID "doimus") with hostapd, an interface
//     address of 192.168.4.1/24 and dnsmasq for DHCP.
//  4. Serve an HTTP config API on port 80 (GET /scan, POST /configure).
//  5. On successful credentials, persist them and reboot. The board joins the
//     user's network on the next boot, in managed mode, via doimus-wifi.sh
//     (doimus-wifi.service) — this radio (Unisoc AW859A / sprdwl_ng) does not
//     associate when an in-process join follows an AP teardown, while a cold
//     managed-mode join does.
//
// hostapd/dnsmasq/wpa_supplicant are driven directly (not via NetworkManager,
// which the Armbian minimal image does not ship). The AW859A (Unisoc UWE5622,
// sprdwl_ng) driver supports AP mode via hostapd on 2.4 GHz.
//
// Build: GOARCH=arm64 GOOS=linux go build -o dist/doimus-provision ./cmd/provision

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/config"
)

const (
	sentinelDir  = "/var/lib/doimus-provision"
	sentinelPath = sentinelDir + "/provisioned"
	apSSID       = "doimus"
	apPassword   = "doimussetup"
	apAddress    = "192.168.4.1"
	apCIDR       = "192.168.4.1/24"
	configPort   = "80"
	hostapdConf  = "/etc/hostapd/doimus.conf"
	dnsmasqConf  = "/etc/dnsmasq.d/doimus.conf"
	// logFilePath lives on the FAT32 config partition (label DOIMUS), which is
	// readable from macOS/Windows. Re-mount the SD card to read the log.
	logFilePath = "/boot/doimus/provision.log"
)

var (
	mu             sync.Mutex
	wifiIface      string
	hostapd        *exec.Cmd
	dnsmasq        *exec.Cmd
	cachedNetworks []wifiNetwork
	configured     bool
)

// setupWindowDuration bounds how long the setup AP stays on air. The AP uses a
// fixed, publicly documented passphrase, so leaving it up indefinitely would let
// anyone in range reconfigure the hub. After this window the AP is torn down;
// a reboot re-arms it.
const setupWindowDuration = 15 * time.Minute

type wifiNetwork struct {
	SSID    string `json:"ssid"`
	RSSI    int    `json:"rssi"`
	Secured bool   `json:"secured"`
}

type configureRequest struct {
	SSID     string `json:"ssid"`
	Password string `json:"password"`
}

type configureResponse struct {
	IP    string `json:"ip,omitempty"`
	Error string `json:"error,omitempty"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// Also write logs to the FAT config partition if it is mounted, so the
	// boot log can be read from any computer.
	if f, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		log.Printf("logging to %s (read it by re-mounting the SD card)", logFilePath)
	} else {
		log.Printf("could not open %s: %v — logging to stderr only", logFilePath, err)
	}
	log.Println("doimus-provision (WiFi AP mode) starting")
	logFileContents(hostapdConf)

	// Check sentinel in both locations (primary + backup).
	if _, err := os.Stat(sentinelPath); err == nil {
		log.Println("already provisioned (sentinel exists), exiting")
		os.Exit(0)
	}
	if _, err := os.Stat("/opt/doimus/data/provisioned"); err == nil {
		log.Println("already provisioned (backup sentinel exists), exiting")
		os.Exit(0)
	}

	os.MkdirAll("/opt/doimus/data", 0755)
	os.Setenv("DOIMUS_DATA", "/opt/doimus/data")
	// Generate pairing PIN on first run.
	if _, err := os.Stat(config.PinFilePath()); os.IsNotExist(err) {
		pin, err := config.GeneratePIN()
		if err != nil {
			log.Fatalf("generate pairing PIN: %v", err)
		}
		if err := os.WriteFile(config.PinFilePath(), []byte(pin+"\n"), 0600); err != nil {
			log.Fatalf("write pairing PIN: %v", err)
		}
		log.Printf("generated pairing PIN for first-run provisioning")
	} else if err != nil {
		log.Fatalf("check pairing PIN file: %v", err)
	}

	// Load the wireless driver (the AW859A/AW859A is driven by sprdwl_ng via
	// aw859a-wifi.service, but make sure it is loaded before we look).
	exec.Command("modprobe", "sprdwl_ng").Run()
	exec.Command("rfkill", "unblock", "wifi").Run()

	// Wait for the wireless interface to appear (the module may take a moment).
	wifiIface = waitForWifiIface(60 * time.Second)
	if wifiIface == "" {
		logDiagnostics("")
		log.Fatal("no wireless interface found after 60s")
	}
	log.Printf("wireless interface: %s", wifiIface)
	logDiagnostics(wifiIface)

	// The WiFi join is owned by doimus-wifi.sh (doimus-wifi.service), which
	// runs before this service: by the time we get here either the sentinel
	// exists (checked above — already provisioned) or no credentials are
	// known, so AP mode is the only remaining path.

	// Scan for networks BEFORE entering AP mode. Scanning while the radio is an
	// access point retunes it off the AP channel and stops beacons, which drops
	// the phone and makes the AP vanish — so the scan is done once, here, in
	// managed mode, and the result is cached for GET /scan.
	log.Println("scanning for WiFi networks (before AP mode)...")
	cachedNetworks = scanNetworksOnce(wifiIface)
	log.Printf("scan found %d networks", len(cachedNetworks))

	// Stop Docker to free memory for hostapd (AP beacon needs ~1MB).
	exec.Command("systemctl", "stop", "docker").Run()
	exec.Command("ip", "link", "del", "docker0").Run()
	exec.Command("sync").Run()
	if f, err := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0); err == nil {
		f.WriteString("3\n")
		f.Close()
	}
	time.Sleep(5 * time.Second)

	if err := ensureAP(wifiIface); err != nil {
		log.Printf("ERROR: could not bring up AP: %v", err)
		logDiagnostics(wifiIface)
		teardownAP(wifiIface)
		os.Exit(1)
	}
	log.Printf("AP up: SSID=%q password=%q address=%s", apSSID, apPassword, apAddress)
	go setupWindow()

	mux := http.NewServeMux()
	mux.HandleFunc("/scan", handleScan)
	mux.HandleFunc("/pin", handlePin)
	mux.HandleFunc("/configure", handleConfigure)
	mux.HandleFunc("/", handleIndex)

	// Log every request: a phone that joins the AP but never reaches the API is
	// then visible as "no request line at all" rather than a silent failure.
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("HTTP %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		mux.ServeHTTP(w, r)
	})

	log.Printf("HTTP config server listening on :%s", configPort)
	if err := http.ListenAndServe(":"+configPort, logged); err != nil {
		log.Fatalf("HTTP server: %v", err)
	}
}

// waitForWifiIface polls until a wireless interface shows up (up to timeout).
func waitForWifiIface(timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if iface := detectWifiIface(); iface != "" {
			return iface
		}
		exec.Command("modprobe", "sprdwl_ng").Run()
		time.Sleep(3 * time.Second)
	}
	return ""
}

// detectWifiIface finds a wireless interface via /sys/class/net.
func detectWifiIface() string {
	entries, _ := os.ReadDir("/sys/class/net")
	for _, e := range entries {
		if _, err := os.Stat("/sys/class/net/" + e.Name() + "/wireless"); err == nil {
			return e.Name()
		}
	}
	return ""
}

// logDiagnostics dumps wireless state to the log so a failed AP bring-up can be
// diagnosed from the board's log file (no serial console needed).
func logDiagnostics(iface string) {
	log.Println("--- wireless diagnostics ---")
	if out, err := output("rfkill", "list"); err == nil {
		log.Printf("rfkill: %s", strings.TrimSpace(out))
	}
	if out, err := output("iw", "reg", "get"); err == nil {
		log.Printf("reg: %s", strings.TrimSpace(out))
	}
	if iface != "" {
		if out, err := output("iw", "dev", iface, "info"); err == nil {
			log.Printf("iw dev %s info: %s", iface, strings.TrimSpace(out))
		}
		if out, err := output("iw", "list"); err == nil {
			log.Printf("supported modes: %s", extractModes(out))
		}
	}
	if out, err := output("dmesg"); err == nil {
		var lines []string
		for _, l := range strings.Split(out, "\n") {
			ll := strings.ToLower(l)
			if strings.Contains(ll, "sprd") || strings.Contains(ll, "wlan") || strings.Contains(ll, "wcn") || strings.Contains(ll, "cfg80211") {
				lines = append(lines, l)
			}
		}
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		for _, l := range lines {
			log.Printf("dmesg: %s", l)
		}
	}
	log.Println("--- end diagnostics ---")
}

// logFileContents logs a config file's contents (e.g. the hostapd config), so
// the exact configuration the flashed image is running travels with the log on
// the config partition.
func logFileContents(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("could not read %s: %v", path, err)
		return
	}
	log.Printf("--- %s ---", path)
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		log.Printf("  %s", line)
	}
	log.Printf("--- end %s ---", path)
}

// extractModes pulls the "Supported interface modes" block from `iw list`.
func extractModes(iwList string) string {
	var modes []string
	inBlock := false
	for _, line := range strings.Split(iwList, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Supported interface modes:") {
			inBlock = true
			continue
		}
		if inBlock {
			if strings.HasPrefix(t, "*") {
				modes = append(modes, strings.TrimSpace(strings.TrimPrefix(t, "*")))
			} else if t != "" {
				break
			}
		}
	}
	return strings.Join(modes, ", ")
}

// ensureAP configures the interface with a static address and starts hostapd
// and dnsmasq as child processes.
func ensureAP(iface string) error {
	// Free memory for hostapd: the AP beacon needs ~1MB and the board is
	// memory-constrained. Docker (and its bridge) must be down first or the
	// beacon set fails with ENOMEM ("Cannot allocate memory").
	exec.Command("systemctl", "stop", "docker").Run()
	exec.Command("ip", "link", "del", "docker0").Run()
	// Force the kernel to reclaim page cache and slab memory so hostapd
	// can allocate the beacon buffer. On memory-constrained boards (Orange Pi,
	// ~1 GB RAM) a plain sleep is not enough — Docker's memory is still
	// held by the kernel's page cache.
	exec.Command("sync").Run()
	if f, err := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0); err == nil {
		f.WriteString("3\n")
		f.Close()
	}
	time.Sleep(5 * time.Second)

	// Bring the interface up. The AP *address* is applied only after hostapd
	// has switched the interface to AP mode: changing the interface type can
	// flush existing addresses, which would leave dnsmasq with nothing to bind
	// DHCP to and the phone without a lease.
	run("ip", "link", "set", iface, "down")
	run("ip", "addr", "flush", "dev", iface)
	if out, err := output("ip", "link", "set", iface, "up"); err != nil {
		return fmt.Errorf("ip link up: %v — %s", err, out)
	}
	time.Sleep(1 * time.Second)

	// Start hostapd with debug verbosity so an association failure (wrong
	// passphrase, unsupported rates, WMM off while HT is advertised) lands in the
	// config-partition log, where it can be read by re-mounting the SD card.
	hostapd = exec.Command("hostapd", "-d", hostapdConf)
	hostapd.Stdout = log.Writer()
	hostapd.Stderr = log.Writer()
	if err := hostapd.Start(); err != nil {
		return fmt.Errorf("hostapd start: %v", err)
	}
	// Detect an early exit: a bad config or an unsupported mode makes hostapd
	// quit immediately. Signal(0) still succeeds on a zombie, so we must Wait.
	// Capture the command locally: teardownAP sets the package var to nil, and
	// the goroutine must not read it after that.
	hostapdExit := make(chan error, 1)
	hp := hostapd
	go func() { hostapdExit <- hp.Wait() }()
	select {
	case err := <-hostapdExit:
		hostapd = nil
		return fmt.Errorf("hostapd exited during startup: %v (see hostapd output above)", err)
	case <-time.After(5 * time.Second):
	}

	// Now that the interface is an AP, apply its address (replace is idempotent).
	if out, err := output("ip", "addr", "replace", apCIDR, "dev", iface); err != nil {
		return fmt.Errorf("ip addr replace: %v — %s", err, out)
	}
	if out, err := output("ip", "-4", "addr", "show", iface); err == nil {
		log.Printf("AP interface address: %s", strings.TrimSpace(out))
	}

	// Start dnsmasq (DHCP for the phone).
	dnsmasq = exec.Command("dnsmasq", "--keep-in-foreground", "--conf-file="+dnsmasqConf)
	dnsmasq.Stdout = log.Writer()
	dnsmasq.Stderr = log.Writer()
	if err := dnsmasq.Start(); err != nil {
		return fmt.Errorf("dnsmasq start: %v", err)
	}
	// dnsmasq usually exits immediately on a bad config (e.g. port 53 in use)
	// or when it cannot bind the interface — catch that here instead of leaving
	// the phone without a DHCP lease.
	dnsmasqExit := make(chan error, 1)
	dm := dnsmasq
	go func() { dnsmasqExit <- dm.Wait() }()
	select {
	case err := <-dnsmasqExit:
		dnsmasq = nil
		return fmt.Errorf("dnsmasq exited during startup: %v (see output above)", err)
	case <-time.After(3 * time.Second):
	}

	// Verify the interface is actually in AP mode.
	if typ := ifaceType(iface); typ != "" && typ != "AP" {
		log.Printf("WARNING: %s is in mode %q, expected AP", iface, typ)
	} else if typ == "AP" {
		log.Printf("%s is in AP mode", iface)
	}
	return nil
}

// ifaceType returns the nl80211 mode of the interface (e.g. "AP", "managed").
func ifaceType(iface string) string {
	out, err := output("iw", "dev", iface, "info")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "type ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "type "))
		}
	}
	return ""
}

// teardownAP stops hostapd/dnsmasq, any client supplicant/DHCP client, and
// clears the AP address.
func teardownAP(iface string) {
	// hostapd is reaped by the goroutine started in ensureAP — only kill here.
	if hostapd != nil && hostapd.Process != nil {
		hostapd.Process.Kill()
		hostapd = nil
	}
	if dnsmasq != nil && dnsmasq.Process != nil {
		dnsmasq.Process.Kill()
		dnsmasq = nil
	}
	// A supplicant or DH client from a client-join attempt would fight the AP
	// (or hold the interface in station mode) if left running.
	exec.Command("pkill", "-x", "wpa_supplicant").Run()
	exec.Command("pkill", "-x", "dhclient").Run()
	run("ip", "link", "set", iface, "down")
	run("ip", "addr", "flush", "dev", iface)
	time.Sleep(1 * time.Second)
}

// setupWindow closes the setup AP after setupWindowDuration so a never-configured
// hub does not leave a known-password setup network on air indefinitely. It keeps
// the service alive after closing the AP; a reboot opens a fresh setup window.
func setupWindow() {
	log.Printf("setup window open for %s", setupWindowDuration)
	time.Sleep(setupWindowDuration)

	mu.Lock()
	defer mu.Unlock()
	if configured {
		return // already provisioned; the AP is down and gone for good
	}
	log.Printf("setup window closed after %s — stopping the setup AP. Power-cycle the hub to reopen it.", setupWindowDuration)
	teardownAP(wifiIface)
}

// handlePin returns the pairing PIN generated during provisioning.
func handlePin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pin := ""
	if data, err := os.ReadFile(config.PinFilePath()); err == nil {
		pin = strings.TrimSpace(string(data))
	}
	if pin == "" {
		writeJSON(w, http.StatusNotFound, configureResponse{Error: "pairing PIN not available yet"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"pin": pin})
}

// handleScan returns the networks found during the pre-AP scan. It never scans
// live: scanning while in AP mode would retune the radio and drop the client.
func handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	mu.Lock()
	list := make([]wifiNetwork, len(cachedNetworks))
	copy(list, cachedNetworks)
	mu.Unlock()
	log.Printf("/scan -> %d networks", len(list))
	writeJSON(w, http.StatusOK, list)
}

// scanNetworksOnce runs a few `iw scan` passes (call it only in managed mode,
// before the AP is up) and merges the results. A single scan right after the
// radio comes up is often partial, so one pass is not enough.
func scanNetworksOnce(iface string) []wifiNetwork {
	run("ip", "link", "set", iface, "up")
	time.Sleep(2 * time.Second)

	merged := map[string]wifiNetwork{}
	var order []string
	for pass := 1; pass <= 3; pass++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out, err := exec.CommandContext(ctx, "iw", "dev", iface, "scan").CombinedOutput()
		cancel()
		if err != nil {
			log.Printf("iw scan pass %d failed: %v — %s", pass, err, strings.TrimSpace(string(out)))
		} else {
			for _, n := range parseIwScan(string(out)) {
				if prev, ok := merged[n.SSID]; !ok {
					merged[n.SSID] = n
					order = append(order, n.SSID)
				} else if n.RSSI > prev.RSSI {
					merged[n.SSID] = n
				}
			}
		}
		time.Sleep(2 * time.Second)
	}

	nets := make([]wifiNetwork, 0, len(order))
	names := make([]string, 0, len(order))
	for _, s := range order {
		nets = append(nets, merged[s])
		names = append(names, s)
	}
	log.Printf("scan found %d networks: %s", len(nets), strings.Join(names, ", "))
	return nets
}

// handleConfigure persists WiFi credentials and reboots so the next boot can join.
func handleConfigure(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req configureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, configureResponse{Error: "invalid JSON"})
		return
	}
	if req.SSID == "" {
		writeJSON(w, http.StatusBadRequest, configureResponse{Error: "empty SSID"})
		return
	}

	mu.Lock()
	defer mu.Unlock()

	log.Printf("configuring WiFi: SSID=%s", req.SSID)

	// Save the credentials and reboot — the join itself happens on the next
	// boot, in managed mode, via doimus-wifi.sh. Joining in-session (right
	// after tearing the AP down) does not work on this radio: the AW859A
	// never associates AP→client in-process ("did not associate within 30s"
	// on the board), while the same credentials join fine from a cold boot.
	// It would also block this handler for up to 60s — past the app's 20s
	// request timeout, which the app reads as "provisioning started" while
	// the hub is actually stuck.
	if err := persistWifiConfig(req.SSID, req.Password); err != nil {
		log.Printf("persist wifi config: %v", err)
		writeJSON(w, http.StatusInternalServerError, configureResponse{Error: "could not save WiFi credentials"})
		return
	}
	configured = true

	writeJSON(w, http.StatusOK, configureResponse{})

	// Reboot after a short delay so the HTTP response lands and the board
	// boots in normal mode (WiFi via doimus-wifi.service, hub via
	// doimus-docker.service).
	go func() {
		time.Sleep(2 * time.Second)
		exec.Command("sync").Run()
		log.Println("provisioning complete, rebooting...")
		exec.Command("reboot").Run()
	}()
}

// persistWifiConfig writes WiFi credentials to the persistent data directory
// so they survive reboots and can be read by doimus-wifi.service.
func persistWifiConfig(ssid, password string) error {
	if err := os.MkdirAll("/opt/doimus/data", 0755); err != nil {
		return err
	}
	content := fmt.Sprintf("ssid=%s\npassword=%s\n", ssid, password)
	return os.WriteFile("/opt/doimus/data/wifi.conf", []byte(content), 0600)
}

// The WiFi join lives in doimus-wifi.sh (doimus-wifi.service), not here:
// joining in-process right after an AP teardown does not associate on the
// AW859A radio, while a cold managed-mode join on the next boot does. The
// sentinel is therefore written by doimus-wifi.sh after a *verified* join
// (association + DHCP lease) — "provisioned" means joined, not "credentials
// received", so a wrong password re-arms the setup AP instead of bricking
// the board into a network-less normal boot.

// handleIndex serves a minimal HTML page for browser-based debugging.
func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Doimus Provisioning</title></head>
<body>
<h1>Doimus WiFi Provisioning</h1>
<p>Connect to the "doimus" WiFi network and use the mobile app to configure.</p>
<p>API: GET /scan, POST /configure {"ssid":"...","password":"..."}</p>
</body></html>`)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// parseIwScan extracts SSID/signal/security from `iw dev <iface> scan` output.
func parseIwScan(out string) []wifiNetwork {
	networks := []wifiNetwork{}
	seen := make(map[string]bool)
	var cur wifiNetwork
	var secure bool
	flush := func() {
		if cur.SSID != "" && !seen[cur.SSID] {
			cur.Secured = secure
			seen[cur.SSID] = true
			networks = append(networks, cur)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "BSS "):
			flush()
			cur = wifiNetwork{}
			secure = false
		case strings.HasPrefix(t, "SSID:"):
			cur.SSID = strings.TrimSpace(strings.TrimPrefix(t, "SSID:"))
		case strings.HasPrefix(t, "signal:"):
			fmt.Sscanf(strings.TrimPrefix(t, "signal:"), "%d", &cur.RSSI)
		case strings.HasPrefix(t, "RSN:") || strings.HasPrefix(t, "WPA:"):
			secure = true
		}
	}
	flush()
	return networks
}

func run(name string, args ...string) {
	exec.Command(name, args...).Run()
}

func output(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}
