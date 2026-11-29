package web

import (
	"testing"

	"digitdns/internal/database"
)

// The exposure policy is the part of the panel that decides whether an
// administrator's login page is reachable from the network at all, so it is
// tested as a pure decision rather than by standing up listeners.
func TestPanelListenAddress(t *testing.T) {
	cases := []struct {
		name       string
		domain     string
		bindHost   string
		webPort    int
		exposure   string
		wantAddr   string
		wantPublic bool
	}{
		{
			name:     "no domain keeps the fail-closed loopback bind",
			bindHost: "0.0.0.0",
			webPort:  27586,
			wantAddr: "127.0.0.1:27586",
		},
		{
			name:     "a configured domain is reachable on both families",
			domain:   "panel.example.com",
			bindHost: "0.0.0.0",
			webPort:  27586,
			wantAddr: "[::]:27586",
		},
		{
			name:       "the wizard's public HTTP choice is the documented exception",
			bindHost:   "0.0.0.0",
			webPort:    27586,
			exposure:   "public-http",
			wantAddr:   "[::]:27586",
			wantPublic: true,
		},
		{
			name:     "an explicit bind host wins over the wildcard",
			bindHost: "10.0.0.5",
			webPort:  27586,
			exposure: "public-http",
			wantAddr: "10.0.0.5:27586",
			// publicHTTP is still true: the warning belongs to the choice, not
			// to which address it was applied to.
			wantPublic: true,
		},
		{
			name:     "a domain keeps HTTPS even if the wizard chose public HTTP",
			domain:   "panel.example.com",
			bindHost: "0.0.0.0",
			webPort:  27586,
			exposure: "public-http",
			wantAddr: "[::]:27586",
			// With a domain the listener is HTTPS, so this is not the plain-HTTP
			// warning case.
			wantPublic: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := &database.ServerSettings{
				BindHost:      tc.bindHost,
				WebPort:       tc.webPort,
				PanelExposure: tc.exposure,
			}
			addr, public := panelListenAddress(tc.domain, settings)
			if addr != tc.wantAddr || public != tc.wantPublic {
				t.Fatalf("panelListenAddress(%q, %+v) = %q, %v; want %q, %v",
					tc.domain, settings.Snapshot(), addr, public, tc.wantAddr, tc.wantPublic)
			}
		})
	}
}
