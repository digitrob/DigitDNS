package dns

import (
	"testing"

	"digitdns/internal/core/matcher"
	"digitdns/internal/database"
)

type namedDeviceAccess struct{}

func (n *namedDeviceAccess) IsIPAllowed(ip string) (*database.Client, bool) {
	return &database.Client{
		Name:        "Home LAN",
		DeviceNames: map[string]string{"192.168.2.19": "MacBook"},
	}, true
}

func (n *namedDeviceAccess) IsAllowAll() bool { return false }

func TestDeviceNameForIPResolvesOnlyNamedAddresses(t *testing.T) {
	h := NewHandler(&namedDeviceAccess{}, nil, matcher.NewMatcher(), nil, nil, "198.51.100.1")
	if got := h.deviceNameForIP("192.168.2.19"); got != "MacBook" {
		t.Errorf("named device = %q, want MacBook", got)
	}
	if got := h.deviceNameForIP("192.168.2.20"); got != "" {
		t.Errorf("unnamed device = %q, want empty", got)
	}

	// No access provider: the live log still works, it just has no device to name.
	h = NewHandler(nil, nil, matcher.NewMatcher(), nil, nil, "198.51.100.1")
	if got := h.deviceNameForIP("192.168.2.19"); got != "" {
		t.Errorf("no access provider = %q, want empty", got)
	}
}
