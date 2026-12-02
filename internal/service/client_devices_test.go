package service

import (
	"testing"

	"digitdns/internal/aggregate"
	"digitdns/internal/database"
)

func newDeviceTestClient(ips []string) *database.Client {
	return &database.Client{AllowedIPs: ips}
}

func TestEffectiveDeviceTrackingDefaultsByRangeSize(t *testing.T) {
	small := newDeviceTestClient([]string{"192.168.2.0/24"})
	if got := EffectiveDeviceTracking(small); got != DeviceTrackingAuto {
		t.Errorf("small LAN = %q, want %q", got, DeviceTrackingAuto)
	}
	if !DeviceEligible(small.AllowedIPs) {
		t.Error("small LAN is not device-eligible")
	}

	single := newDeviceTestClient([]string{"192.168.2.10"})
	if got := EffectiveDeviceTracking(single); got != DeviceTrackingOff {
		t.Errorf("single address = %q, want %q", got, DeviceTrackingOff)
	}
	if DeviceEligible(single.AllowedIPs) {
		t.Error("single address should not be device-eligible")
	}

	large := newDeviceTestClient([]string{"10.0.0.0/8"})
	if got := EffectiveDeviceTracking(large); got != DeviceTrackingOff {
		t.Errorf("large range = %q, want %q", got, DeviceTrackingOff)
	}
	if !DeviceEligible(large.AllowedIPs) {
		t.Error("large range should be eligible, but default off")
	}

	forced := newDeviceTestClient([]string{"10.0.0.0/8"})
	forced.DeviceTracking = DeviceTrackingManual
	if got := EffectiveDeviceTracking(forced); got != DeviceTrackingManual {
		t.Errorf("explicit manual = %q, want %q", got, DeviceTrackingManual)
	}
}

func TestSetDeviceNameRequiresCoverageAndCanClear(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	client, err := svc.ProvisionClient(CreateClientRequest{
		Name:           "LAN",
		IPs:            []string{"192.168.2.0/24"},
		DeviceTracking: DeviceTrackingManual,
	})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}

	updated, err := svc.SetDeviceName(client.ID, "192.168.2.19", "MacBook")
	if err != nil {
		t.Fatalf("SetDeviceName: %v", err)
	}
	if got := updated.DeviceNames["192.168.2.19"]; got != "MacBook" {
		t.Fatalf("name = %q, want MacBook", got)
	}

	if _, err := svc.SetDeviceName(client.ID, "203.0.113.9", "Outside"); err == nil {
		t.Fatal("SetDeviceName accepted an address outside the account")
	}

	cleared, err := svc.SetDeviceName(client.ID, "192.168.2.19", "")
	if err != nil {
		t.Fatalf("clear name: %v", err)
	}
	if len(cleared.DeviceNames) != 0 {
		t.Errorf("device names after clear = %v, want empty", cleared.DeviceNames)
	}
}

func TestSetDeviceNameRejectsHostBitsAndLongNames(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	client, err := svc.ProvisionClient(CreateClientRequest{Name: "LAN", IPs: []string{"192.168.2.0/24"}})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}
	if _, err := svc.SetDeviceName(client.ID, "192.168.2.0/24", "Subnet"); err == nil {
		t.Fatal("SetDeviceName accepted a CIDR as a device address")
	}
	long := make([]byte, 81)
	for i := range long {
		long[i] = 'a'
	}
	if _, err := svc.SetDeviceName(client.ID, "192.168.2.19", string(long)); err == nil {
		t.Fatal("SetDeviceName accepted an 81-character name")
	}
}

func TestDeviceCountsByClientCountsFoundDevicesNotJustNames(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	lan, err := svc.ProvisionClient(CreateClientRequest{
		Name: "Home LAN", IPs: []string{"192.168.2.0/24"}, DeviceTracking: DeviceTrackingAuto,
	})
	if err != nil {
		t.Fatalf("ProvisionClient LAN: %v", err)
	}
	if _, err := svc.SetDeviceName(lan.ID, "192.168.2.19", "MacBook"); err != nil {
		t.Fatalf("SetDeviceName: %v", err)
	}
	single, err := svc.ProvisionClient(CreateClientRequest{Name: "Single", IP: "203.0.113.8"})
	if err != nil {
		t.Fatalf("ProvisionClient single: %v", err)
	}

	top := aggregate.Top{Items: []aggregate.TopItem{
		{Value: "192.168.2.19", Count: 10}, // named already
		{Value: "192.168.2.20", Count: 4},  // discovered
		{Value: "203.0.113.8", Count: 9},   // single-IP account, not tracked
	}}
	counts := svc.DeviceCountsByClient(top)
	if counts[lan.ID] != 2 {
		t.Errorf("LAN device count = %d, want 2 (one named, one found)", counts[lan.ID])
	}
	if _, ok := counts[single.ID]; ok {
		t.Errorf("single-IP account has a device count %d, want none", counts[single.ID])
	}
}
