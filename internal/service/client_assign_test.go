package service

import (
	"errors"
	"testing"
)

func TestAssignClientIPAppendsAndMovesAtomically(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	first, err := svc.ProvisionClient(CreateClientRequest{Name: "First"})
	if err != nil {
		t.Fatalf("ProvisionClient first: %v", err)
	}
	second, err := svc.ProvisionClient(CreateClientRequest{Name: "Second"})
	if err != nil {
		t.Fatalf("ProvisionClient second: %v", err)
	}

	target, previous, err := svc.AssignClientIP(first.ID, "203.0.113.10", false)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if previous != nil {
		t.Fatalf("append returned previous owner %v", previous)
	}
	if len(target.AllowedIPs) != 1 || target.AllowedIPs[0] != "203.0.113.10" {
		t.Fatalf("first allowed IPs = %v", target.AllowedIPs)
	}

	if _, _, err := svc.AssignClientIP(second.ID, "203.0.113.10", false); err == nil {
		t.Fatal("duplicate append did not conflict")
	} else {
		var conflict *IPConflictError
		if !errors.As(err, &conflict) || conflict.OwnerID != first.ID {
			t.Fatalf("duplicate error = %v, want conflict with owner %s", err, first.ID)
		}
	}

	target, previous, err = svc.AssignClientIP(second.ID, "203.0.113.10", true)
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if previous == nil || previous.ID != first.ID || len(previous.AllowedIPs) != 0 {
		t.Fatalf("move previous = %+v, want first with no addresses", previous)
	}
	if len(target.AllowedIPs) != 1 || target.AllowedIPs[0] != "203.0.113.10" {
		t.Fatalf("moved target allowed IPs = %v", target.AllowedIPs)
	}

	// The resolver index must follow the transaction, not the next restart.
	if got := indexedIP(t, svc, "203.0.113.10"); got != second.ID {
		t.Errorf("indexed owner = %q, want %q", got, second.ID)
	}
}

func TestAssignClientIPHonoursDeviceLimit(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	client, err := svc.ProvisionClient(CreateClientRequest{Name: "One device", MaxDevices: 1})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}
	if _, _, err := svc.AssignClientIP(client.ID, "203.0.113.20", false); err != nil {
		t.Fatalf("first address: %v", err)
	}
	if _, _, err := svc.AssignClientIP(client.ID, "203.0.113.21", false); !errors.Is(err, ErrDeviceLimit) {
		t.Fatalf("second address error = %v, want ErrDeviceLimit", err)
	}
}

func TestAssignClientIPUnlimitedKeepsAdding(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	client, err := svc.ProvisionClient(CreateClientRequest{Name: "Unlimited", MaxDevices: -1})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}
	for _, ip := range []string{"203.0.113.40", "203.0.113.41", "203.0.113.42", "203.0.113.43", "203.0.113.44", "203.0.113.45", "203.0.113.46"} {
		if _, _, err := svc.AssignClientIP(client.ID, ip, false); err != nil {
			t.Fatalf("assign %s: %v", ip, err)
		}
	}
	stored, err := svc.GetClient(client.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.AllowedIPs) != 7 {
		t.Fatalf("unlimited account has %v, want 7 addresses", stored.AllowedIPs)
	}
}

func TestAssignClientIPRefusesToMoveAHostOutOfACIDR(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	owner, err := svc.ProvisionClient(CreateClientRequest{Name: "CIDR owner"})
	if err != nil {
		t.Fatalf("ProvisionClient owner: %v", err)
	}
	target, err := svc.ProvisionClient(CreateClientRequest{Name: "Target"})
	if err != nil {
		t.Fatalf("ProvisionClient target: %v", err)
	}
	if _, _, err := svc.AssignClientIP(owner.ID, "203.0.113.0/24", false); err != nil {
		t.Fatalf("CIDR assign: %v", err)
	}
	if _, _, err := svc.AssignClientIP(target.ID, "203.0.113.30", true); err == nil {
		t.Fatal("moving a host out of a CIDR succeeded")
	}
}
