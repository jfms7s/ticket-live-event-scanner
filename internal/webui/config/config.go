// Package config loads web-ui-api configuration from environment variables.
package config

import (
	"fmt"
	"log"
	"net/netip"
	"strings"

	"github.com/jfms7s/ticket-live-event-scanner/internal/envconfig"
)

// Config holds web-ui-api's runtime configuration.
type Config struct {
	// DatabasePath is DATABASE_PATH, the SQLite file.
	DatabasePath string
	// DatabaseAllowEmpty is DATABASE_ALLOW_EMPTY=true: start on an empty
	// SQLite file (a fresh install). Otherwise that start is refused (see
	// store.Options.AllowEmpty).
	DatabaseAllowEmpty bool
	// BackupDir is BACKUP_DIR, where a copy of the database is written
	// once a day (see package backup). Empty (the default) turns backups off.
	BackupDir  string
	ListenAddr string
	// CORSOrigin is the dashboard origin allowed to call the API; empty
	// (the default) sends no CORS headers.
	CORSOrigin string
	// TrustedProxies is TRUSTED_PROXY_CIDRS, the comma-separated CIDRs of
	// the proxies whose X-Forwarded-For the rate limit believes. Empty (the
	// default) trusts none: the client is the connection's peer.
	TrustedProxies []netip.Prefix
}

// Load builds a Config from environment variables, terminating the process
// (via log.Fatalf) if a required variable is missing or a value is malformed.
func Load() Config {
	trusted, err := ParseCIDRs(envconfig.String("TRUSTED_PROXY_CIDRS", ""))
	if err != nil {
		log.Fatalf("TRUSTED_PROXY_CIDRS: %v", err)
	}
	return Config{
		DatabasePath:       envconfig.Required("DATABASE_PATH"),
		DatabaseAllowEmpty: envconfig.Bool("DATABASE_ALLOW_EMPTY"),
		BackupDir:          envconfig.String("BACKUP_DIR", ""),
		ListenAddr:         envconfig.String("LISTEN_ADDR", ":8080"),
		CORSOrigin:         envconfig.String("CORS_ORIGIN", ""),
		TrustedProxies:     trusted,
	}
}

// ParseCIDRs parses a comma-separated list of CIDRs (e.g.
// "10.0.0.0/8,fd00::/8"); blanks are skipped. A bare address is refused, so
// a typo cannot silently trust nothing or everything, and so is a prefix of
// length 0 (0.0.0.0/0, ::/0), which trusts every peer.
func ParseCIDRs(raw string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR: %w", part, err)
		}
		if p.Bits() == 0 {
			// Every peer would be a trusted proxy, so any client could
			// name its own address in X-Forwarded-For.
			return nil, fmt.Errorf("%q trusts every address as a proxy, so any client could choose its own rate-limit key; list the proxies' range", part)
		}
		prefixes = append(prefixes, p.Masked())
	}
	return prefixes, nil
}
