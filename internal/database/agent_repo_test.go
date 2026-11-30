package database

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"digitdns/internal/crypto"
)

func newAgentTestDB(t *testing.T) *DB {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	c, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	db, err := Open(filepath.Join(t.TempDir(), "agents.db"), c)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestAgentEnrolmentRoundTrip(t *testing.T) {
	db := newAgentTestDB(t)

	token, _, err := db.CreateEnrolmentToken("DE", "DE-1")
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	agent, secret, err := db.EnrolAgent(token, "91.0.0.1", "1.0.0")
	if err != nil {
		t.Fatalf("enrol: %v", err)
	}
	if agent.Country != "DE" || !agent.Enabled {
		t.Fatalf("unexpected agent: %+v", agent)
	}
	if secret == "" {
		t.Fatal("enrol must return a key")
	}

	// The key authenticates, and a wrong one does not.
	if _, err := db.AuthenticateAgent(agent.ID, secret); err != nil {
		t.Fatalf("authenticate with the issued key: %v", err)
	}
	if _, err := db.AuthenticateAgent(agent.ID, secret+"x"); !errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("wrong key should be unauthorized, got %v", err)
	}
}

func TestEnrolmentTokenIsSingleUse(t *testing.T) {
	db := newAgentTestDB(t)

	token, _, err := db.CreateEnrolmentToken("DE", "")
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if _, _, err := db.EnrolAgent(token, "91.0.0.1", "1.0.0"); err != nil {
		t.Fatalf("first enrol: %v", err)
	}
	if _, _, err := db.EnrolAgent(token, "91.0.0.2", "1.0.0"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("a spent token must be rejected, got %v", err)
	}
}

func TestEnrolmentTokenUnknownRejected(t *testing.T) {
	db := newAgentTestDB(t)
	if _, _, err := db.EnrolAgent("agt_nope", "91.0.0.1", "1.0.0"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("unknown token must be rejected, got %v", err)
	}
}

func TestCreateAgentAndRotateKey(t *testing.T) {
	db := newAgentTestDB(t)
	agent, key, err := db.CreateAgent("de", "Frankfurt")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if agent.ID == "" || agent.Country != "DE" || agent.Name != "Frankfurt" || key == "" {
		t.Fatalf("created agent = %+v key %q", agent, key)
	}
	_, secret, ok := strings.Cut(key, ":")
	if !ok {
		t.Fatalf("created key has no id:secret shape: %q", key)
	}
	if _, err := db.AuthenticateAgent(agent.ID, secret); err != nil {
		t.Fatalf("created key does not authenticate: %v", err)
	}
	storedKey, err := db.AgentKey(agent.ID)
	if err != nil || storedKey != key {
		t.Fatalf("AgentKey = %q, %v, want %q", storedKey, err, key)
	}
	rotated, err := db.RotateAgentKey(agent.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rotated == key {
		t.Fatal("rotation returned the same key")
	}
	if _, err := db.AuthenticateAgent(agent.ID, secret); err == nil {
		t.Fatal("the old key still authenticates")
	}
	_, rotatedSecret, _ := strings.Cut(rotated, ":")
	if _, err := db.AuthenticateAgent(agent.ID, rotatedSecret); err != nil {
		t.Fatalf("the new key does not authenticate: %v", err)
	}
	storedKey, err = db.AgentKey(agent.ID)
	if err != nil || storedKey != rotated {
		t.Fatalf("AgentKey after rotate = %q, %v, want %q", storedKey, err, rotated)
	}
}

func TestImportAgentKeyIsReusableAndSafe(t *testing.T) {
	db := newAgentTestDB(t)
	const id = "sharedagent001"
	const secret = "agk_sharedsecret"

	imported, err := db.ImportAgent(id, secret, "gb", "Norwich")
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if imported.ID != id || imported.Country != "GB" || imported.Name != "Norwich" || !imported.Enabled {
		t.Fatalf("imported agent = %+v", imported)
	}
	if _, err := db.AuthenticateAgent(id, secret); err != nil {
		t.Fatalf("pasted key does not authenticate: %v", err)
	}
	if _, err := db.AuthenticateAgent(id, secret+"x"); !errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("a wrong secret must not authenticate, got %v", err)
	}
	if stored, err := db.AgentKey(id); err != nil || stored != id+":"+secret {
		t.Fatalf("AgentKey = %q, %v", stored, err)
	}

	// A second paste of the same key is idempotent and must not undo local edits.
	if err := db.SetAgentEnabled(id, false); err != nil {
		t.Fatalf("disable before repeat: %v", err)
	}
	again, err := db.ImportAgent(id, secret, "us", "Renamed")
	if err != nil {
		t.Fatalf("repeat import: %v", err)
	}
	if again.Enabled || again.Country != "GB" || again.Name != "Norwich" {
		t.Fatalf("repeat import changed the local record: %+v", again)
	}
	if _, err := db.ImportAgent(id, "agk_different", "GB", "Other"); !errors.Is(err, ErrAgentExists) {
		t.Fatalf("a different secret for the same id must be refused, got %v", err)
	}
	if _, err := db.ImportAgent("bad/id", secret, "GB", ""); !errors.Is(err, ErrAgentInvalidKey) {
		t.Fatalf("an unsafe id must be refused, got %v", err)
	}
}

func TestReplaceAgentKeyAdoptsPastedIdAndAssignments(t *testing.T) {
	db := newAgentTestDB(t)
	agent, oldKey, err := db.CreateAgent("DE", "DE-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := db.SavePolicy(Policy{
		Key: "domain_agents", Name: "Domain Relay Agents", Category: "custom", Enabled: true,
		CustomDomains: []string{"example.de=" + agent.ID},
	}); err != nil {
		t.Fatalf("save domain assignment: %v", err)
	}
	if err := db.SavePolicy(Policy{
		Key: "service_agents", Name: "Service Relay Agents", Category: "custom", Enabled: true,
		CustomDomains: []string{"tv=" + agent.ID},
	}); err != nil {
		t.Fatalf("save service assignment: %v", err)
	}

	const newID = "sharedagent002"
	const newSecret = "agk_replacement"
	updated, key, err := db.ReplaceAgentKey(agent.ID, newID+":"+newSecret)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if updated.ID != newID || key != newID+":"+newSecret {
		t.Fatalf("replace returned agent %+v key %q", updated, key)
	}
	if _, err := db.AuthenticateAgent(newID, newSecret); err != nil {
		t.Fatalf("pasted key does not authenticate: %v", err)
	}
	if _, err := db.AuthenticateAgent(agent.ID, strings.TrimPrefix(oldKey, agent.ID+":")); !errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("old key still authenticates: %v", err)
	}
	if stored, err := db.AgentKey(newID); err != nil || stored != key {
		t.Fatalf("AgentKey = %q, %v, want %q", stored, err, key)
	}
	if _, err := db.GetAgent(agent.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("old id still resolves: %v", err)
	}

	for _, policyKey := range []string{"domain_agents", "service_agents"} {
		policy, err := db.GetPolicy(policyKey)
		if err != nil {
			t.Fatalf("get %s: %v", policyKey, err)
		}
		if len(policy.CustomDomains) != 1 || !strings.HasSuffix(policy.CustomDomains[0], "="+newID) {
			t.Fatalf("%s = %v, want values pointing at %s", policyKey, policy.CustomDomains, newID)
		}
	}

	other, _, err := db.CreateAgent("GB", "Other")
	if err != nil {
		t.Fatalf("create conflict target: %v", err)
	}
	if _, _, err := db.ReplaceAgentKey(newID, other.ID+":agk_other"); !errors.Is(err, ErrAgentExists) {
		t.Fatalf("replacing with an occupied id must be refused, got %v", err)
	}
	if _, _, err := db.ReplaceAgentKey(newID, "bad/id:secret"); !errors.Is(err, ErrAgentInvalidKey) {
		t.Fatalf("malformed replacement must be refused, got %v", err)
	}
}

func TestAgentListTouchDisableDelete(t *testing.T) {
	db := newAgentTestDB(t)

	token, _, _ := db.CreateEnrolmentToken("DE", "DE-1")
	agent, secret, err := db.EnrolAgent(token, "91.0.0.1", "1.0.0")
	if err != nil {
		t.Fatalf("enrol: %v", err)
	}

	touched, err := db.TouchAgent(agent.ID, "1.0.1", "91.0.0.1", "2001:db8::5", 443, 100, 200, "")
	if err != nil {
		t.Fatalf("touch: %v", err)
	}
	// The caller uses the returned record to update the live router, so it has
	// to be the post-write state rather than the pre-write one.
	if touched.Version != "1.0.1" || touched.BytesIn != 100 || touched.LastSeen.IsZero() {
		t.Fatalf("TouchAgent returned a stale record: %+v", touched)
	}
	got, err := db.GetAgent(agent.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Version != "1.0.1" || got.BytesIn != 100 || got.BytesOut != 200 || got.RelayPort != 443 {
		t.Fatalf("touch not applied: %+v", got)
	}
	if got.PublicIPv6 != "2001:db8::5" || got.IPv6Enabled {
		t.Fatalf("touch IPv6 fields = %q/%v, want the address and the conservative disabled opt-in",
			got.PublicIPv6, got.IPv6Enabled)
	}
	if err := db.RecordAgentPing(agent.ID, 12.5); err != nil {
		t.Fatalf("record ping: %v", err)
	}
	got, _ = db.GetAgent(agent.ID)
	if got.PingMs != 12.5 || got.PingAt.IsZero() {
		t.Fatalf("ping not recorded: %+v", got)
	}

	// EnabledAgentForCountry is what the DNS layer will call.
	if _, err := db.EnabledAgentForCountry("DE"); err != nil {
		t.Fatalf("enabled agent should be found: %v", err)
	}
	if err := db.SetAgentEnabled(agent.ID, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := db.EnabledAgentForCountry("DE"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("disabled agent must not be selected, got %v", err)
	}

	if err := db.DeleteAgent(agent.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.AuthenticateAgent(agent.ID, secret); !errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("a deleted agent's key must stop working, got %v", err)
	}
}

func TestListAgentsHidesSecretHashes(t *testing.T) {
	db := newAgentTestDB(t)

	token, _, _ := db.CreateEnrolmentToken("DE", "DE-1")
	if _, _, err := db.EnrolAgent(token, "91.0.0.1", "1.0.0"); err != nil {
		t.Fatalf("enrol: %v", err)
	}

	agents, err := db.ListAgents()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected one agent, got %d - the key hash is leaking into the list", len(agents))
	}
}
