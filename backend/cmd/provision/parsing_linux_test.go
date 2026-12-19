//go:build linux

package main

import "testing"

// Real `iw dev wlan0 scan` shape: a BSS block per network, SSID/signal/RSN
// lines indented, open networks carrying no RSN/WPA block.
const iwScanOutput = `BSS 02:11:22:33:44:55(on wlan0)
	last seen: 1234.567s [boottime]
	TSF: 123456789 usec (0d, 00:02:03)
	freq: 2412
	beacon interval: 100 TUs
	signal: -45.00 dBm
	capability: ESS Privacy ShortSlotTime (0x0411)
	SSID: HomeNet
	Supported rates: 1.0* 2.0* 5.5* 11.0*
	RSN:	 * Version: 1
		 * Group cipher: CCMP
	WPA:	 * Version: 1
BSS 66:77:88:99:aa:bb(on wlan0)
	signal: -70.50 dBm
	SSID: OpenCafe
	Supported rates: 1.0* 2.0*
BSS aa:bb:cc:dd:ee:ff(on wlan0)
	signal: -60.00 dBm
	SSID: HomeNet
	RSN:	 * Version: 1
BSS 00:11:22:33:44:00(on wlan0)
	signal: -80.00 dBm
	SSID: 
`

func TestParseIwScan(t *testing.T) {
	nets := parseIwScan(iwScanOutput)

	if len(nets) != 2 {
		t.Fatalf("got %d networks (%v), want 2: duplicates and hidden SSIDs are dropped", len(nets), nets)
	}
	if nets[0].SSID != "HomeNet" || nets[0].RSSI != -45 || !nets[0].Secured {
		t.Errorf("nets[0] = %+v, want {HomeNet -45 true} (first BSS of a duplicated SSID kept, RSN marks it secured)", nets[0])
	}
	if nets[1].SSID != "OpenCafe" || nets[1].RSSI != -70 || nets[1].Secured {
		t.Errorf("nets[1] = %+v, want {OpenCafe -70 false} (no RSN/WPA block)", nets[1])
	}
}

func TestParseIwScanEmpty(t *testing.T) {
	if nets := parseIwScan(""); nets == nil || len(nets) != 0 {
		t.Errorf("parseIwScan(\"\") = %v, want a non-nil empty slice", nets)
	}
}

func TestExtractModes(t *testing.T) {
	const iwList = `Wiphy phy0
	Supported interface modes:
		 * IBSS
		 * managed
		 * AP
		 * P2P-client
	Band 1:
		Capabilities: 0x19e6
`
	if got, want := extractModes(iwList), "IBSS, managed, AP, P2P-client"; got != want {
		t.Errorf("extractModes = %q, want %q", got, want)
	}

	if got := extractModes("no modes here\n"); got != "" {
		t.Errorf("extractModes without a block = %q, want empty", got)
	}
}
