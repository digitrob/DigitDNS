package service

import (
	"testing"

	"digitdns/internal/aggregate"
)

func TestQueryCountsByClientMapsAddressesAndUniqueNames(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	byIP, err := svc.ProvisionClient(CreateClientRequest{Name: "By IP", IP: "203.0.113.10"})
	if err != nil {
		t.Fatalf("ProvisionClient by IP: %v", err)
	}
	byName, err := svc.ProvisionClient(CreateClientRequest{Name: "By Name"})
	if err != nil {
		t.Fatalf("ProvisionClient by name: %v", err)
	}
	other, err := svc.ProvisionClient(CreateClientRequest{Name: "Quiet"})
	if err != nil {
		t.Fatalf("ProvisionClient quiet: %v", err)
	}

	top := aggregate.Top{Items: []aggregate.TopItem{
		{Value: "203.0.113.10", Count: 12},
		{Value: "By Name", Count: 4},
	}}
	counts, approximate := svc.QueryCountsByClient(top)
	if approximate {
		t.Fatal("approximate = true, want exact")
	}
	if counts[byIP.ID] != 12 {
		t.Errorf("by-IP count = %d, want 12", counts[byIP.ID])
	}
	if counts[byName.ID] != 4 {
		t.Errorf("by-name count = %d, want 4", counts[byName.ID])
	}
	if counts[other.ID] != 0 {
		t.Errorf("quiet count = %d, want 0", counts[other.ID])
	}
}

func TestQueryCountsByClientMarksAClippedLeaderboardApproximate(t *testing.T) {
	svc, _, cleanup := setupClientFixture(t)
	defer cleanup()

	client, err := svc.ProvisionClient(CreateClientRequest{Name: "Visible", IP: "203.0.113.20"})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}
	counts, approximate := svc.QueryCountsByClient(aggregate.Top{
		Items: []aggregate.TopItem{{Value: "203.0.113.20", Count: 2}},
		Other: 9,
	})
	if !approximate {
		t.Fatal("approximate = false, want true when Other > 0")
	}
	if counts[client.ID] != 2 {
		t.Errorf("count = %d, want 2", counts[client.ID])
	}
}
