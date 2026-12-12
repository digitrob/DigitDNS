package resolution

import "testing"

func TestNormalizeZoneSuffix(t *testing.T) {
	good := map[string]string{
		"Home.Arpa.":           "home.arpa",
		"*.lan":                "lan",
		"168.192.in-addr.arpa": "168.192.in-addr.arpa",
		"_msdcs.corp.example":  "_msdcs.corp.example",
	}
	for in, want := range good {
		got, ok := NormalizeZoneSuffix(in)
		if !ok || got != want {
			t.Errorf("NormalizeZoneSuffix(%q) = %q,%v want %q,true", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", ".", "a..b", "bad label", "-", "*.", "x/y"} {
		if _, ok := NormalizeZoneSuffix(bad); ok {
			t.Errorf("NormalizeZoneSuffix(%q) accepted", bad)
		}
	}
}

func TestLocalZoneIndexMostSpecificSuffixWins(t *testing.T) {
	idx := CompileLocalZones([]LocalZone{
		{Suffix: "home.arpa", Upstream: "192.168.1.1:53", Enabled: true},
		{Suffix: "lab.home.arpa", Upstream: "192.168.1.2:53", Enabled: true},
		{Suffix: "off.example", Upstream: "192.168.1.3:53", Enabled: false},
	})
	cases := map[string]string{
		"nas.home.arpa":      "192.168.1.1:53",
		"deep.lab.home.arpa": "192.168.1.2:53",
		"lab.home.arpa":      "192.168.1.2:53",
	}
	for name, want := range cases {
		zone, ok := idx.Match(name)
		if !ok || zone.Upstream != want {
			t.Errorf("Match(%q) = %q,%v want %q,true", name, zone.Upstream, ok, want)
		}
	}
	if _, ok := idx.Match("off.example"); ok {
		t.Error("disabled zone matched")
	}
	if _, ok := idx.Match("other.example"); ok {
		t.Error("unrelated name matched")
	}
}
