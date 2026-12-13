package public

import (
	"net"
	"testing"
)

func TestIs(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2001:4860:4860::8888": true, "100.63.0.1": true, "172.32.0.1": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "fe80::1": false, "fd00::1": false, "0.0.0.0": false, "0.1.2.3": false,
		"100.64.0.1": false, "224.0.0.1": false, "255.255.255.255": false, "::ffff:127.0.0.1": false,
	} {
		if got := Is(net.ParseIP(addr)); got != want {
			t.Errorf("%s: %v", addr, got)
		}
	}
	if Is(nil) {
		t.Error("no address at all is public")
	}
}
