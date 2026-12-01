package rewrite

import (
	"strings"
	"testing"
)

func TestParseClassifiesEveryValueShape(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		kind  Kind
		value string
	}{
		{"192.0.2.10", KindA, "192.0.2.10"},
		{" 2001:DB8::10 ", KindAAAA, "2001:db8::10"},
		{"NAS.Lab.Example.", KindCNAME, "nas.lab.example"},
		{"nas", KindCNAME, "nas"},
		{`TXT "hello world"`, KindTXT, "hello world"},
		{"nxdomain", KindNXDOMAIN, "NXDOMAIN"},
		{"REFUSED", KindRefused, "REFUSED"},
		{"ServFail", KindServfail, "SERVFAIL"},
		{"", KindInvalid, ""},
		{"bad..name", KindInvalid, ""},
		{"*.example.com", KindInvalid, ""},
		{"999.1.1.1", KindInvalid, ""},
	} {
		got := Parse(tc.raw)
		if got.Kind != tc.kind || got.Value != tc.value {
			t.Errorf("Parse(%q) = %v %q, want %v %q", tc.raw, got.Kind, got.Value, tc.kind, tc.value)
		}
	}
}

func TestNormalizeHostnameAcceptsLocalNames(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{"nas", "nas", true},
		{"NAS.Lab.", "nas.lab", true},
		{"a-b.example", "a-b.example", true},
		{"-bad.example", "", false},
		{"bad-.example", "", false},
		{"bad..example", "", false},
		{"*.example", "", false},
	} {
		got, ok := NormalizeHostname(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeHostname(%q) = %q, %v; want %q, %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeMapCanonicalizesAndRejects(t *testing.T) {
	out, problems := NormalizeMap(map[string]string{
		"NAS.Lab.":   "STORAGE.Lab.",
		"storage":    "10.0.0.5",
		"v6.example": "2001:DB8::5",
		"bad-target": "not a host",
		"self":       "self",
	})
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want two", problems)
	}
	if out["nas.lab"] != "storage.lab" {
		t.Errorf("nas.lab = %q, want the normalized CNAME target", out["nas.lab"])
	}
	if out["storage"] != "10.0.0.5" {
		t.Errorf("storage = %q", out["storage"])
	}
	if out["v6.example"] != "2001:db8::5" {
		t.Errorf("v6.example = %q, want canonical IPv6 text", out["v6.example"])
	}
	if _, ok := out["self"]; ok {
		t.Error("a self-referencing CNAME survived validation")
	}
	if _, ok := out["bad-target"]; ok {
		t.Error("an invalid target survived validation")
	}
	if !strings.Contains(strings.Join(problems, "\n"), "a CNAME cannot point at itself") {
		t.Errorf("problems = %v, want the self-reference reason", problems)
	}
}

func TestNormalizeMapRejectsCNAMEloop(t *testing.T) {
	out, problems := NormalizeMap(map[string]string{
		"a.example": "b.example",
		"b.example": "c.example",
		"c.example": "a.example",
		"d.example": "10.0.0.9",
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "CNAME loop") {
		t.Fatalf("problems = %v, want one loop error", problems)
	}
	for _, host := range []string{"a.example", "b.example", "c.example"} {
		if _, ok := out[host]; ok {
			t.Errorf("%s survived a CNAME loop rejection", host)
		}
	}
	if out["d.example"] != "10.0.0.9" {
		t.Errorf("an unrelated record was dropped: %q", out["d.example"])
	}
}

func TestNormalizeMapKeepsSpecialAndTXTValues(t *testing.T) {
	out, problems := NormalizeMap(map[string]string{
		"deny.example": "NXDOMAIN",
		"txt.example":  `TXT "value"`,
	})
	if len(problems) != 0 {
		t.Fatalf("problems = %v", problems)
	}
	if out["deny.example"] != "NXDOMAIN" || out["txt.example"] != "value" {
		t.Errorf("out = %v", out)
	}
}
