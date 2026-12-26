package docker

import (
	"net/netip"
	"testing"
)

func TestIsRemote(t *testing.T) {
	addrs := []netip.Addr{netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("fd00::5")}
	for remote, want := range map[string]bool{
		"ssh://pi@pi1":                  true,
		"ssh://pi@pi1:22":               true,
		"tcp://192.168.1.6:2376":        true,
		"tcp://[fd00::6]:2376":          true,
		"https://docker.example.com":    true,
		"":                              false,
		"unix:///var/run/docker.sock":   false,
		"npipe:////./pipe/docker":       false,
		"pi1":                           false,
		"tcp://":                        false,
		"tcp://:2375":                   false,
		"tcp://localhost:2375":          false,
		"tcp://LOCALHOST.:2375":         false,
		"tcp://127.0.0.1:2375":          false,
		"tcp://127.1:2375":              false,
		"tcp://2130706433:2375":         false,
		"tcp://0x7f000001:2375":         false,
		"tcp://0.0.0.0:2375":            false,
		"tcp://[::1]:2375":              false,
		"tcp://[::ffff:127.0.0.1]:2375": false,
		"tcp://192.168.1.5:2375":        false,
		"tcp://[fd00::5]:2375":          false,
		"ssh://me@my-mac":               false,
		"ssh://me@My-Mac.lan":           false,
		"ssh://machine@orb":             false,
		"tcp://machine.orb.local:2375":  false,
		"tcp://host.docker.internal":    false,
		"ssh://a b":                     false,
	} {
		if got := IsRemote(remote, "my-mac.local", addrs); got != want {
			t.Errorf("Expected %v for %q, got %v", want, remote, got)
		}
	}
	if IsRemote("ssh://pi@pi1", "", nil) {
		t.Error("Expected a doubt if the name of this machine is unknown")
	}
}
