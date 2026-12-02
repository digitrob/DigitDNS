package service

import (
	"net"
	"strings"

	"digitdns/internal/aggregate"
)

// QueryCountsByClient folds the aggregate's bounded client leaderboard into
// per-account counts for the Users page.
//
// The historical buckets are keyed by source address (an account name is only a
// fallback when the address is absent), so an address is resolved through the
// same IsIPAllowed index the resolver uses, including operator CIDRs. A name is
// used only when it identifies exactly one account: duplicate display names are
// common enough that silently merging them would invent a total.
//
// The second return value is true when the leaderboard clipped at its bound and
// some queries belong to clients it no longer names. Callers label that result
// approximate; a zero in the returned map means "no counted queries", not
// necessarily "no queries at all" when the flag is set.
func (s *ClientService) QueryCountsByClient(top aggregate.Top) (map[string]uint64, bool) {
	counts := make(map[string]uint64)
	clients, err := s.ListClients()
	if err != nil {
		return counts, true
	}
	names := make(map[string][]string)
	for i := range clients {
		c := &clients[i]
		counts[c.ID] = 0
		name := strings.TrimSpace(c.Name)
		if name != "" {
			names[name] = append(names[name], c.ID)
		}
	}
	for _, item := range top.Items {
		value := strings.TrimSpace(item.Value)
		if value == "" {
			continue
		}
		if net.ParseIP(value) != nil {
			if client, ok := s.IsIPAllowed(value); ok && client != nil {
				counts[client.ID] += item.Count
				continue
			}
		}
		if ids := names[value]; len(ids) == 1 {
			counts[ids[0]] += item.Count
		}
	}
	return counts, top.Other > 0
}
