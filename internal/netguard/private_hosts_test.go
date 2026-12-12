package netguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParsePrivateHosts_SplitsNamesAndPrefixes(t *testing.T) {
	names, prefixes, err := ParsePrivateHosts([]string{"NAS.lan.", "10.0.0.20", "10.0.5.7/28", "fd00::20", "::ffff:192.168.1.5", " 10.0.0.30. ", "::ffff:192.168.2.0/120"})
	if err != nil {
		t.Fatalf("ParsePrivateHosts: %v", err)
	}
	if len(names) != 1 || names[0] != "nas.lan" {
		t.Errorf("names = %v, want [nas.lan]", names)
	}
	want := []string{"10.0.0.20/32", "10.0.5.0/28", "fd00::20/128", "192.168.1.5/32", "10.0.0.30/32", "192.168.2.0/24"}
	if len(prefixes) != len(want) {
		t.Fatalf("prefixes = %v, want %v", prefixes, want)
	}
	for i, p := range prefixes {
		if p.String() != want[i] {
			t.Errorf("prefixes[%d] = %s, want %s", i, p, want[i])
		}
	}
}

func TestParsePrivateHosts_RejectsEntriesThatOpenTooMuch(t *testing.T) {
	for _, e := range []string{
		"127.0.0.1", "::1", "8.8.8.8", "0.0.0.0/0", "10.0.0.0/7", "172.0.0.0/8",
		"169.254.169.254", "100.100.100.200", "fd00:ec2::254", "fe80::1%eth0",
		"*.lan", "nas.lan:5000", "http://nas.lan", "[fd00::1]", "10.1", "nas..lan", "",
	} {
		if _, _, err := ParsePrivateHosts([]string{e}); err == nil {
			t.Errorf("ParsePrivateHosts(%q) = nil error, want a rejection", e)
		}
	}
}

func listedPolicy(t *testing.T, entries ...string) Policy {
	t.Helper()
	names, prefixes, err := ParsePrivateHosts(entries)
	if err != nil {
		t.Fatalf("ParsePrivateHosts: %v", err)
	}
	return Policy{PrivateHosts: names, PrivatePrefixes: prefixes}
}

func TestCheckIP_PrivatePrefixOpensOnlyListedAddresses(t *testing.T) {
	p := listedPolicy(t, "10.0.0.20", "100.64.0.0/10")
	for _, a := range []string{"10.0.0.20", "::ffff:10.0.0.20", "100.70.1.1"} {
		if err := p.CheckIP(mustAddr(t, a)); err != nil {
			t.Errorf("CheckIP(%s) = %v, want allowed", a, err)
		}
	}
	err := p.CheckIP(mustAddr(t, "10.0.0.21"))
	var be *BlockedError
	if !errors.As(err, &be) || be.Class != ClassPrivate {
		t.Errorf("CheckIP(10.0.0.21) = %v, want a private-class refusal", err)
	}
	// Alibaba metadata sits inside the listed CGNAT range.
	if err := p.CheckIP(mustAddr(t, "100.100.100.200")); !errors.Is(err, ErrBlocked) {
		t.Errorf("CheckIP(100.100.100.200) = %v, want ErrBlocked", err)
	}
}

// controlFor picks the hook the dialer runs on each resolved IP, so this
// covers what a listed name can reach whatever its DNS answers.
func TestControlFor_ListedNameOpensPrivateOnly(t *testing.T) {
	p := listedPolicy(t, "nas.lan")
	cases := []struct {
		dial, connect string
		allowed       bool
	}{
		{"nas.lan:443", "10.0.0.20:443", true},
		{"NAS.lan.:443", "[fd00::20]:443", true},
		{"router.lan:443", "10.0.0.1:443", false},
		{"nas.lan:443", "127.0.0.1:443", false},
		{"nas.lan:443", "169.254.169.254:80", false},
		{"nas.lan:443", "[fd00:ec2::254]:80", false},
	}
	for _, c := range cases {
		err := p.controlFor(c.dial)("tcp", c.connect, nil)
		if c.allowed != (err == nil) {
			t.Errorf("dial %s connecting %s: err = %v, want allowed=%v", c.dial, c.connect, err, c.allowed)
		}
	}
}

// Through the real transport: listing a name that resolves to loopback must
// not open loopback.
func TestTransport_ListedNameDoesNotOpenLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("reached"))
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndexByte(srv.URL, ':')+1:]

	client := &http.Client{Transport: listedPolicy(t, "localhost").Transport(), Timeout: 5 * time.Second}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost:"+port+"/", nil)
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected loopback dial to be refused")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Errorf("err = %v, want ErrBlocked", err)
	}
}

func TestListsHost_NamesAndAddresses(t *testing.T) {
	p := listedPolicy(t, "nas.lan", "10.0.5.0/28")
	for host, want := range map[string]bool{
		"nas.lan": true, "NAS.LAN.": true, "10.0.5.3": true, "[10.0.5.3]": true,
		"router.lan": false, "10.0.5.16": false, "nas.lan.evil.com": false,
	} {
		if got := p.ListsHost(host); got != want {
			t.Errorf("ListsHost(%q) = %v, want %v", host, got, want)
		}
	}
}
