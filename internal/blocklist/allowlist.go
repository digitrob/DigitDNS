package blocklist

import (
	"net"
	"net/url"
	"strings"
)

// AllowlistStats reports one whitelist import.
type AllowlistStats struct {
	Parsed  int `json:"parsed"`
	Skipped int `json:"skipped"`
}

// ParseAllowlist extracts domains from a plain text or AdGuard allowlist file.
// It accepts the same useful DNS forms as the blocklist parser: plain domains,
// hosts lines, @@ exceptions, ||domain^, wildcard *.domain and adblock anchors.
// Rules whose meaning depends on URL, cosmetic or client context are skipped.
func ParseAllowlist(text string) ([]string, AllowlistStats) {
	var stats AllowlistStats
	seen := map[string]bool{}
	out := make([]string, 0)

	add := func(raw string) {
		domain, ok := normalizeAllowlistDomain(raw)
		if !ok {
			stats.Skipped++
			return
		}
		if seen[domain] {
			return
		}
		seen[domain] = true
		out = append(out, domain)
		stats.Parsed++
	}

	for lineNo, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if lineNo == 0 {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		if line == "" || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "#") ||
			strings.HasPrefix(line, "//") || strings.HasPrefix(line, "[") {
			continue
		}
		if strings.Contains(line, "##") || strings.Contains(line, "#@#") ||
			strings.Contains(line, "#$#") || strings.Contains(line, "#%#") ||
			strings.Contains(line, "#?#") {
			stats.Skipped++
			continue
		}
		if len(line) > 4096 {
			stats.Skipped++
			continue
		}
		line = strings.TrimPrefix(line, "@@")
		line = strings.TrimSpace(line)
		if line == "" {
			stats.Skipped++
			continue
		}
		// Modifiers that change the target set are not represented by a bare
		// domain. $important is harmless; everything else is skipped.
		if i := strings.IndexByte(line, '$'); i >= 0 {
			mods := strings.ToLower(line[i+1:])
			line = strings.TrimSpace(line[:i])
			skip := false
			for _, mod := range strings.Split(mods, ",") {
				mod = strings.TrimSpace(mod)
				if mod != "" && mod != "important" {
					skip = true
					break
				}
			}
			if skip {
				stats.Skipped++
				continue
			}
		}
		if line == "" {
			stats.Skipped++
			continue
		}
		// Hosts line: an address followed by one or more hostnames.
		fields := strings.Fields(line)
		if len(fields) >= 2 && net.ParseIP(fields[0]) != nil {
			for _, host := range fields[1:] {
				if strings.HasPrefix(host, "#") {
					break
				}
				add(host)
			}
			continue
		}
		add(fields[0])
	}
	return out, stats
}

func normalizeAllowlistDomain(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 && !strings.Contains(raw[:i], ":") {
		raw = raw[:i]
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", false
		}
		raw = u.Hostname()
	}
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "||"))
	raw = strings.TrimPrefix(raw, "|")
	raw = strings.TrimSuffix(raw, "^")
	raw = strings.TrimSuffix(raw, "|")
	wildcard := strings.HasPrefix(raw, "*.")
	raw = strings.TrimPrefix(raw, "*.")
	if raw == "" {
		return "", false
	}
	d, ok := normalizeRule(raw)
	if !ok {
		return "", false
	}
	if wildcard {
		return "*." + d, true
	}
	return d, true
}
