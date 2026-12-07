package service

import (
	"fmt"
	"net"
	"slices"
	"strings"

	"digitdns/internal/aggregate"
	"digitdns/internal/database"
)

const (
	DeviceTrackingOff    = "off"
	DeviceTrackingAuto   = "auto"
	DeviceTrackingManual = "manual"
)

// NormalizeDeviceTracking validates the stored policy. Empty means "use the
// account's default", which EffectiveDeviceTracking resolves.
func NormalizeDeviceTracking(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", true
	case DeviceTrackingOff:
		return DeviceTrackingOff, true
	case DeviceTrackingAuto:
		return DeviceTrackingAuto, true
	case DeviceTrackingManual:
		return DeviceTrackingManual, true
	default:
		return "", false
	}
}

// DeviceEligible reports whether an account can have LAN child devices. A
// single host address is one device, so it never gets the device card.
func DeviceEligible(ips []string) bool {
	if len(ips) > 1 {
		return true
	}
	for _, raw := range ips {
		if strings.Contains(raw, "/") {
			return true
		}
	}
	return false
}

// EffectiveDeviceTracking resolves the empty policy. A small LAN defaults to
// automatic discovery; a large range or a single address stays off so a mobile
// operator's address space does not produce a device roster.
func EffectiveDeviceTracking(c *database.Client) string {
	if c == nil {
		return DeviceTrackingOff
	}
	switch c.DeviceTracking {
	case DeviceTrackingOff, DeviceTrackingAuto, DeviceTrackingManual:
		return c.DeviceTracking
	}
	if !DeviceEligible(c.AllowedIPs) {
		return DeviceTrackingOff
	}
	if smallDeviceRange(c.AllowedIPs) {
		return DeviceTrackingAuto
	}
	return DeviceTrackingOff
}

func smallDeviceRange(ips []string) bool {
	if len(ips) > 8 {
		return false
	}
	for _, raw := range ips {
		if !strings.Contains(raw, "/") {
			continue
		}
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			continue
		}
		ones, bits := network.Mask.Size()
		if bits == 32 && ones < 16 {
			return false
		}
		if bits == 128 && ones < 48 {
			return false
		}
	}
	return true
}

// SetDeviceName assigns or clears a friendly name for one LAN device. The IP
// must be covered by one of the account's allowed addresses or CIDRs, so a name
// cannot be attached to a device the resolver would not attribute to it.
func (s *ClientService) SetDeviceName(id, ip, name string) (*database.Client, error) {
	ip = strings.TrimSpace(ip)
	if net.ParseIP(ip) == nil || strings.Contains(ip, "/") {
		return nil, fmt.Errorf("device address must be a host IP")
	}
	name = strings.TrimSpace(name)
	if len(name) > 80 {
		return nil, fmt.Errorf("device name is too long")
	}
	var out *database.Client
	_, err := s.db.UpdateClient(id, func(c *database.Client) error {
		out = c
		if !deviceCovered(c.AllowedIPs, ip) {
			return fmt.Errorf("device %s is not covered by this account's allowed ranges", ip)
		}
		if name == "" {
			if c.DeviceNames != nil {
				delete(c.DeviceNames, ip)
				if len(c.DeviceNames) == 0 {
					c.DeviceNames = nil
				}
			}
			return nil
		}
		if c.DeviceNames == nil {
			c.DeviceNames = map[string]string{}
		}
		c.DeviceNames[ip] = name
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

// ClientDevice is one LAN child as the panel and the Android app show it.
type ClientDevice struct {
	IP      string `json:"ip"`
	Name    string `json:"name"`
	Queries uint64 `json:"queries"`
	// Profile is the LAN device's filtering-profile override; empty inherits the
	// account's FilterProfileID.
	Profile string `json:"profile,omitempty"`
	// Kind is the operator's pictogram choice (pc, laptop, phone, ...). Empty
	// keeps the generic device icon.
	Kind string `json:"kind,omitempty"`
}

// ClientDeviceList is the resolved LAN roster for one account and one range.
type ClientDeviceList struct {
	Devices     []ClientDevice `json:"devices"`
	Seen        []ClientDevice `json:"seen"`
	Tracking    string         `json:"tracking"`
	Eligible    bool           `json:"eligible"`
	Approximate bool           `json:"approximate"`
	Unavailable bool           `json:"unavailable"`
	Range       string         `json:"range"`
}

// DescribeClientDevices builds the LAN roster shared by the web panel and the v3
// API. The aggregate's bounded client table supplies the observed addresses;
// names and the tracking policy come from the account record. Named devices are
// always listed first, then discovered unnamed addresses, each group by IP.
func (s *ClientService) DescribeClientDevices(c *database.Client, top aggregate.Top, unavailable bool, window string) ClientDeviceList {
	out := ClientDeviceList{
		Tracking:    EffectiveDeviceTracking(c),
		Unavailable: unavailable,
		Approximate: !unavailable && top.Other > 0,
		Range:       window,
	}
	out.Devices = []ClientDevice{}
	out.Seen = []ClientDevice{}
	if c == nil {
		return out
	}
	out.Eligible = DeviceEligible(c.AllowedIPs)
	if !out.Eligible || out.Tracking == DeviceTrackingOff {
		return out
	}
	names := c.DeviceNames
	profiles := c.DeviceProfiles
	kinds := c.DeviceKinds
	observed := map[string]uint64{}
	if !unavailable {
		for _, item := range top.Items {
			ip := strings.TrimSpace(item.Value)
			if net.ParseIP(ip) == nil {
				continue
			}
			if owner, ok := s.IsIPAllowed(ip); ok && owner != nil && owner.ID == c.ID {
				observed[ip] += item.Count
			}
		}
	}
	if out.Tracking == DeviceTrackingAuto {
		for ip, count := range observed {
			if _, named := names[ip]; !named {
				out.Devices = append(out.Devices, ClientDevice{IP: ip, Queries: count, Profile: profiles[ip], Kind: kinds[ip]})
			}
		}
	}
	for ip, name := range names {
		out.Devices = append(out.Devices, ClientDevice{IP: ip, Name: name, Queries: observed[ip], Profile: profiles[ip], Kind: kinds[ip]})
	}
	if out.Tracking == DeviceTrackingManual {
		for ip, count := range observed {
			if _, named := names[ip]; !named {
				out.Seen = append(out.Seen, ClientDevice{IP: ip, Queries: count, Profile: profiles[ip], Kind: kinds[ip]})
			}
		}
	}
	slices.SortFunc(out.Devices, func(a, b ClientDevice) int {
		aNamed, bNamed := strings.TrimSpace(a.Name) != "", strings.TrimSpace(b.Name) != ""
		if aNamed != bNamed {
			if aNamed {
				return -1
			}
			return 1
		}
		return strings.Compare(a.IP, b.IP)
	})
	slices.SortFunc(out.Seen, func(a, b ClientDevice) int { return strings.Compare(a.IP, b.IP) })
	return out
}

// DeviceCountsByClient reports how many devices each account has been seen
// with, for the Users roster badge. The count is the union of the operator's
// named devices and the source addresses in the selected range's bounded client
// leaderboard. It is only produced for accounts that are eligible for LAN
// tracking and have tracking enabled. The badge therefore says "found
// devices", not "named devices"; a zero result still means no counted device.
func (s *ClientService) DeviceCountsByClient(top aggregate.Top) map[string]int {
	counts := make(map[string]int)
	clients, err := s.ListClients()
	if err != nil {
		return counts
	}
	observed := make(map[string]map[string]bool, len(clients))
	for i := range clients {
		c := &clients[i]
		if !DeviceEligible(c.AllowedIPs) || EffectiveDeviceTracking(c) == DeviceTrackingOff {
			continue
		}
		seen := make(map[string]bool, len(c.DeviceNames)+4)
		for ip := range c.DeviceNames {
			seen[ip] = true
		}
		observed[c.ID] = seen
		counts[c.ID] = len(seen)
	}
	for _, item := range top.Items {
		ip := strings.TrimSpace(item.Value)
		if net.ParseIP(ip) == nil {
			continue
		}
		owner, ok := s.IsIPAllowed(ip)
		if !ok || owner == nil {
			continue
		}
		seen, tracked := observed[owner.ID]
		if !tracked || seen[ip] {
			continue
		}
		seen[ip] = true
		counts[owner.ID]++
	}
	return counts
}

// SetDeviceProfile assigns or clears a filtering-profile override for one LAN
// device. Empty profile restores inheritance from the account.
func (s *ClientService) SetDeviceProfile(id, ip, profile string) (*database.Client, error) {
	ip = strings.TrimSpace(ip)
	if net.ParseIP(ip) == nil || strings.Contains(ip, "/") {
		return nil, fmt.Errorf("device address must be a host IP")
	}
	profile = strings.TrimSpace(profile)
	var out *database.Client
	_, err := s.db.UpdateClient(id, func(c *database.Client) error {
		out = c
		if !deviceCovered(c.AllowedIPs, ip) {
			return fmt.Errorf("device %s is not covered by this account's allowed ranges", ip)
		}
		if profile == "" {
			if c.DeviceProfiles != nil {
				delete(c.DeviceProfiles, ip)
				if len(c.DeviceProfiles) == 0 {
					c.DeviceProfiles = nil
				}
			}
			return nil
		}
		if c.DeviceProfiles == nil {
			c.DeviceProfiles = map[string]string{}
		}
		c.DeviceProfiles[ip] = profile
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

// SetDeviceKind assigns or clears one LAN device's pictogram. Empty restores
// the generic device icon. The IP must be covered by the account's ranges for
// the same reason SetDeviceName insists on it: the roster only ever lists
// addresses the resolver attributes to this account.
func (s *ClientService) SetDeviceKind(id, ip, kind string) (*database.Client, error) {
	ip = strings.TrimSpace(ip)
	if net.ParseIP(ip) == nil || strings.Contains(ip, "/") {
		return nil, fmt.Errorf("device address must be a host IP")
	}
	rawKind := kind
	kind, ok := NormalizeDeviceKind(kind)
	if !ok {
		return nil, fmt.Errorf("unknown device kind %q", rawKind)
	}
	var out *database.Client
	_, err := s.db.UpdateClient(id, func(c *database.Client) error {
		out = c
		if !deviceCovered(c.AllowedIPs, ip) {
			return fmt.Errorf("device %s is not covered by this account's allowed ranges", ip)
		}
		if kind == "" {
			if c.DeviceKinds != nil {
				delete(c.DeviceKinds, ip)
				if len(c.DeviceKinds) == 0 {
					c.DeviceKinds = nil
				}
			}
			return nil
		}
		if c.DeviceKinds == nil {
			c.DeviceKinds = map[string]string{}
		}
		c.DeviceKinds[ip] = kind
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

// SetClientIcon assigns or clears the pictogram shown beside this account in
// the Users roster. Empty restores the default person icon.
func (s *ClientService) SetClientIcon(id, icon string) (*database.Client, error) {
	rawIcon := icon
	icon, ok := NormalizeDeviceKind(icon)
	if !ok {
		return nil, fmt.Errorf("unknown icon %q", rawIcon)
	}
	var out *database.Client
	_, err := s.db.UpdateClient(id, func(c *database.Client) error {
		out = c
		c.Icon = icon
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

func deviceCovered(allowed []string, ip string) bool {
	parsed := net.ParseIP(ip)
	for _, raw := range allowed {
		if strings.Contains(raw, "/") {
			_, network, err := net.ParseCIDR(raw)
			if err == nil && network.Contains(parsed) {
				return true
			}
			continue
		}
		if raw == ip {
			return true
		}
	}
	return false
}
