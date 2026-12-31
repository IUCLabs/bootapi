package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// patchedDevice records whether the fake NetBox saw a PATCH on device 12.
var patchedDevice atomic.Bool

// fakeNetBox serves canned NetBox v4.x JSON for the endpoints bootapi calls.
// The payloads are trimmed but structurally faithful to real API responses.
func fakeNetBox(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	// Interfaces filtered by MAC -> the interface (with nested device brief).
	mux.HandleFunc("/api/dcim/interfaces/", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Token testtoken" {
			http.Error(w, `{"detail":"auth"}`, http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		switch {
		case q.Get("mac_address") == "aa:bb:cc:00:11:22":
			writeJSON(w, `{"count":1,"results":[
				{"id":40,"name":"eth0","mac_address":"AA:BB:CC:00:11:22",
				 "untagged_vlan":{"vid":100,"name":"prod"},
				 "device":{"id":12,"name":"web01","slug":""}}]}`)
		case q.Get("device_id") == "12":
			// Full interface list for the device (two NICs).
			writeJSON(w, `{"count":2,"results":[
				{"id":40,"name":"eth0","mac_address":"AA:BB:CC:00:11:22","untagged_vlan":{"vid":100,"name":"prod"}},
				{"id":41,"name":"eth1","mac_address":"AA:BB:CC:00:11:33"}]}`)
		default:
			writeJSON(w, `{"count":0,"results":[]}`)
		}
	})

	// Device detail (GET) + pxe_enabled write (PATCH).
	mux.HandleFunc("/api/dcim/devices/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/12/") {
			patchedDevice.Store(true)
			writeJSON(w, `{"id":12,"name":"web01"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/12/") {
			writeJSON(w, `{
				"id":12,"name":"web01",
				"platform":{"id":3,"name":"AlmaLinux 9","slug":"almalinux9"},
				"role":{"id":2,"name":"K8s Worker","slug":"kubernetes-worker"},
				"site":{"slug":"syd1"},
				"primary_ip":{"address":"10.0.1.20/24"},
				"custom_fields":{"domain":"syd1.au.unkin.net","gateway":"10.0.1.254","nameservers":"10.0.0.1,10.0.0.2","provision_template":null,"pxe_enabled":true}}`)
			return
		}
		// name= query (HostByName)
		if r.URL.Query().Get("name") == "web01" {
			writeJSON(w, `{"count":1,"results":[{"id":12,"name":"web01"}]}`)
			return
		}
		writeJSON(w, `{"count":0,"results":[]}`)
	})

	// IP addresses for the device: eth0 has the primary, eth1 a second addr.
	mux.HandleFunc("/api/ipam/ip-addresses/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"count":2,"results":[
			{"address":"10.0.1.20/24","assigned_object_id":40,"custom_fields":{"gateway":null}},
			{"address":"10.9.9.5/24","assigned_object_id":41,"custom_fields":{"gateway":"10.9.9.1"}}]}`)
	})

	return httptest.NewServer(mux)
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func newTestClient(t *testing.T, base string) *Client {
	t.Helper()
	return New(Options{BaseURL: base, Token: "testtoken"})
}

func TestHostByMAC(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	h, err := c.HostByMAC(context.Background(), "AA-BB-CC-00-11-22")
	if err != nil {
		t.Fatalf("HostByMAC: %v", err)
	}
	if h.Hostname != "web01" {
		t.Errorf("hostname = %q, want web01", h.Hostname)
	}
	if h.FQDN != "web01.syd1.au.unkin.net" {
		t.Errorf("fqdn = %q", h.FQDN)
	}
	if h.Platform != "almalinux9" || h.OSFamily != "almalinux" || h.OSVersion != "9" {
		t.Errorf("platform=%q family=%q version=%q", h.Platform, h.OSFamily, h.OSVersion)
	}
	if h.Role != "kubernetes-worker" {
		t.Errorf("role = %q", h.Role)
	}
	if h.PrimaryIP != "10.0.1.20" {
		t.Errorf("primaryIP = %q", h.PrimaryIP)
	}
	if h.DeviceID != 12 {
		t.Errorf("deviceID = %d, want 12", h.DeviceID)
	}
	if h.PXEEnabled == nil || !*h.PXEEnabled || !h.ShouldPXEInstall() {
		t.Errorf("pxe_enabled = %v, want true", h.PXEEnabled)
	}
	if len(h.Nameservers) != 2 || h.Nameservers[0] != "10.0.0.1" {
		t.Errorf("nameservers = %v", h.Nameservers)
	}
	if len(h.Interfaces) != 2 {
		t.Fatalf("interfaces = %d, want 2", len(h.Interfaces))
	}
	// Primary interface (eth0, carrying the primary IP) must sort first.
	pi := h.PrimaryInterface()
	if pi == nil || pi.Name != "eth0" || !pi.Primary {
		t.Fatalf("primary interface = %+v", pi)
	}
	if pi.MAC != "aa:bb:cc:00:11:22" {
		t.Errorf("primary MAC = %q (want normalized lower-colon)", pi.MAC)
	}
	if pi.IP != "10.0.1.20" || pi.Netmask != "255.255.255.0" || pi.PrefixLen != 24 {
		t.Errorf("primary iface addr = %+v", pi)
	}
	// eth0 gateway comes from the device custom field (its IP had none).
	if pi.Gateway != "10.0.1.254" {
		t.Errorf("primary gateway = %q, want device CF 10.0.1.254", pi.Gateway)
	}
	if pi.VLAN != 100 {
		t.Errorf("primary vlan = %d", pi.VLAN)
	}
	// eth1's IP custom field gateway wins over the device default.
	for i := range h.Interfaces {
		if h.Interfaces[i].Name == "eth1" {
			if h.Interfaces[i].Gateway != "10.9.9.1" {
				t.Errorf("eth1 gateway = %q, want per-IP CF 10.9.9.1", h.Interfaces[i].Gateway)
			}
		}
	}
}

func TestHostByMACNotFound(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	_, err := c.HostByMAC(context.Background(), "de:ad:be:ef:00:00")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestHostByName(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	// FQDN input should be reduced to the short name for the NetBox query.
	h, err := c.HostByName(context.Background(), "web01.syd1.au.unkin.net")
	if err != nil {
		t.Fatalf("HostByName: %v", err)
	}
	if h.Hostname != "web01" || h.PrimaryIP != "10.0.1.20" {
		t.Errorf("host = %+v", h)
	}
}

func TestHostByNameNotFound(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.HostByName(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestAuthTokenRequired(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	// Client with the wrong token -> NetBox 403 -> surfaced as an error.
	c := New(Options{BaseURL: srv.URL, Token: "wrong"})
	if _, err := c.HostByMAC(context.Background(), "aa:bb:cc:00:11:22"); err == nil {
		t.Fatal("expected an auth error, got nil")
	}
}

func TestSetPXEEnabled(t *testing.T) {
	srv := fakeNetBox(t)
	defer srv.Close()
	patchedDevice.Store(false)
	c := newTestClient(t, srv.URL)

	if err := c.SetPXEEnabled(context.Background(), 12, false); err != nil {
		t.Fatalf("SetPXEEnabled: %v", err)
	}
	if !patchedDevice.Load() {
		t.Error("expected a PATCH to device 12, got none")
	}
}

// pxeFieldNetBox fakes NetBox's custom-field validation for a PATCH on device
// 12: fieldType "text" rejects a JSON boolean and "boolean" rejects a string,
// each with a 400; "" means the field does not exist, so every value is
// rejected. The 400 bodies are NetBox v4.6.5's. status overrides the response.
func pxeFieldNetBox(t *testing.T, fieldType string, status int) (*httptest.Server, *[]any) {
	t.Helper()
	var sent []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/dcim/devices/12/" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			CustomFields map[string]any `json:"custom_fields"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode PATCH body: %v", err)
		}
		v := body.CustomFields["pxe_enabled"]
		sent = append(sent, v)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_, isStr := v.(string)
		_, isBool := v.(bool)
		if (fieldType == "text" && isStr) || (fieldType == "boolean" && isBool) {
			writeJSON(w, `{"id":12,"name":"web01"}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		switch fieldType {
		case "text":
			writeJSON(w, `{"__all__":["Invalid value for custom field 'pxe_enabled': Value must be a string."]}`)
		case "boolean":
			writeJSON(w, `{"__all__":["Invalid value for custom field 'pxe_enabled': Value must be true or false."]}`)
		default:
			writeJSON(w, `{"custom_fields":{"pxe_enabled":"Custom field 'pxe_enabled' does not exist for this object type."}}`)
		}
	}))
	return srv, &sent
}

func TestSetPXEEnabledEncoding(t *testing.T) {
	cases := []struct {
		name      string
		fieldType string
		status    int
		enabled   bool
		wantSent  []any
		wantErr   bool
		notFound  bool
	}{
		{name: "text field takes the string", fieldType: "text", enabled: false, wantSent: []any{"false"}},
		{name: "text field enable", fieldType: "text", enabled: true, wantSent: []any{"true"}},
		{name: "boolean field falls back to bool", fieldType: "boolean", enabled: false, wantSent: []any{"false", false}},
		{name: "boolean field enable", fieldType: "boolean", enabled: true, wantSent: []any{"true", true}},
		{name: "missing field fails", fieldType: "", enabled: false, wantSent: []any{"false", false}, wantErr: true},
		{name: "server error is not retried", fieldType: "text", status: http.StatusInternalServerError, wantSent: []any{"false"}, wantErr: true},
		{name: "forbidden is not retried", fieldType: "text", status: http.StatusForbidden, wantSent: []any{"false"}, wantErr: true},
		{name: "unknown device", fieldType: "text", status: http.StatusNotFound, wantSent: []any{"false"}, wantErr: true, notFound: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := pxeFieldNetBox(t, tc.fieldType, tc.status)
			defer srv.Close()
			err := newTestClient(t, srv.URL).SetPXEEnabled(context.Background(), 12, tc.enabled)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.notFound && !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v, want ErrNotFound", err)
			}
			if !reflect.DeepEqual(*sent, tc.wantSent) {
				t.Errorf("PATCHed pxe_enabled values = %#v, want %#v", *sent, tc.wantSent)
			}
		})
	}
}

func TestSetPXEEnabledBothRejectedReportsBoth(t *testing.T) {
	srv, _ := pxeFieldNetBox(t, "", 0)
	defer srv.Close()
	err := newTestClient(t, srv.URL).SetPXEEnabled(context.Background(), 12, false)
	if err == nil {
		t.Fatal("expected an error when NetBox rejects both encodings")
	}
	got := err.Error()
	if !strings.Contains(got, "string rejected") || !strings.Contains(got, "boolean rejected") {
		t.Errorf("error %q must name both rejected encodings", got)
	}
	if n := strings.Count(got, "does not exist for this object type"); n != 2 {
		t.Errorf("error %q must carry both NetBox rejection bodies, found %d", got, n)
	}
	if n := strings.Count(got, "netbox patch device 12"); n != 1 {
		t.Errorf("error %q repeats the device prefix %d times, want once", got, n)
	}
}

func TestCfBool(t *testing.T) {
	tr := true
	cases := []struct {
		cf   map[string]any
		want *bool
	}{
		{map[string]any{"pxe_enabled": true}, &tr},
		{map[string]any{"pxe_enabled": false}, boolp(false)},
		{map[string]any{"pxe_enabled": "true"}, &tr},
		{map[string]any{"pxe_enabled": "false"}, boolp(false)},
		{map[string]any{"pxe_enabled": "FALSE"}, boolp(false)},
		{map[string]any{"pxe_enabled": ""}, nil},
		{map[string]any{"pxe_enabled": "flase"}, nil},
		{map[string]any{"pxe_enabled": nil}, nil},
		{map[string]any{}, nil},
	}
	for _, c := range cases {
		got := cfBool(c.cf, "pxe_enabled")
		switch {
		case got == nil && c.want == nil:
		case got != nil && c.want != nil && *got == *c.want:
		default:
			t.Errorf("cfBool(%v) = %v, want %v", c.cf, got, c.want)
		}
	}
}

func boolp(b bool) *bool { return &b }

func TestNormalizeMAC(t *testing.T) {
	cases := map[string]string{
		"AA:BB:CC:00:11:22": "aa:bb:cc:00:11:22",
		"aa-bb-cc-00-11-22": "aa:bb:cc:00:11:22",
		"aabb.cc00.1122":    "aa:bb:cc:00:11:22",
		"AABBCC001122":      "aa:bb:cc:00:11:22",
	}
	for in, want := range cases {
		if got := normalizeMAC(in); got != want {
			t.Errorf("normalizeMAC(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitPlatform(t *testing.T) {
	cases := []struct{ in, fam, ver string }{
		{"almalinux9", "almalinux", "9"},
		{"fedora42", "fedora", "42"},
		{"rocky9.4", "rocky", "9"},
		{"debian", "debian", ""},
	}
	for _, c := range cases {
		f, v := splitPlatform(c.in)
		if f != c.fam || v != c.ver {
			t.Errorf("splitPlatform(%q) = (%q,%q), want (%q,%q)", c.in, f, v, c.fam, c.ver)
		}
	}
}

func TestNetmaskFor(t *testing.T) {
	cases := map[int]string{24: "255.255.255.0", 16: "255.255.0.0", 25: "255.255.255.128", 0: ""}
	for prefix, want := range cases {
		if got := netmaskFor(prefix); got != want {
			t.Errorf("netmaskFor(%d) = %q, want %q", prefix, got, want)
		}
	}
}
