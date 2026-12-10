package config

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

func TestParseCIDRs(t *testing.T) {
	cases := []struct {
		raw  string
		want []netip.Prefix
	}{
		{"", nil},
		{" , ", nil},
		{"10.0.0.0/8", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
		{"10.1.2.3/8, fd00::/8", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}},
	}
	for _, tc := range cases {
		got, err := ParseCIDRs(tc.raw)
		if err != nil {
			t.Errorf("ParseCIDRs(%q): %v", tc.raw, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseCIDRs(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestParseCIDRsRejectsNonCIDRs(t *testing.T) {
	for _, raw := range []string{"10.0.0.1", "10.0.0.0/33", "proxy", "10.0.0.0/8,nope"} {
		if _, err := ParseCIDRs(raw); err == nil {
			t.Errorf("ParseCIDRs(%q) accepted it", raw)
		}
	}
}

func TestParseCIDRsRejectsTrustingEveryAddress(t *testing.T) {
	for _, raw := range []string{"0.0.0.0/0", "::/0", "10.42.0.0/16, 0.0.0.0/0", "1.2.3.4/0"} {
		_, err := ParseCIDRs(raw)
		if err == nil {
			t.Errorf("ParseCIDRs(%q) accepted it", raw)
			continue
		}
		if !strings.Contains(err.Error(), "every address") {
			t.Errorf("ParseCIDRs(%q) error = %q, want it to say it trusts every address", raw, err)
		}
	}
}

func TestLoadReadsTheEnvironment(t *testing.T) {
	t.Setenv("DATABASE_PATH", "/tmp/x.db")
	t.Setenv("DATABASE_ALLOW_EMPTY", "true")
	t.Setenv("BACKUP_DIR", "/backups")
	t.Setenv("LISTEN_ADDR", ":9090")
	t.Setenv("CORS_ORIGIN", "https://dash.example")
	t.Setenv("TRUSTED_PROXY_CIDRS", "10.1.2.3/8")

	got := Load()
	want := Config{
		DatabasePath:       "/tmp/x.db",
		DatabaseAllowEmpty: true,
		BackupDir:          "/backups",
		ListenAddr:         ":9090",
		CORSOrigin:         "https://dash.example",
		TrustedProxies:     []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_PATH", "/tmp/x.db")
	t.Setenv("DATABASE_ALLOW_EMPTY", "")
	t.Setenv("BACKUP_DIR", "")
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("CORS_ORIGIN", "")
	t.Setenv("TRUSTED_PROXY_CIDRS", "")

	got := Load()
	if got.ListenAddr != ":8080" || got.DatabaseAllowEmpty || got.BackupDir != "" || got.CORSOrigin != "" || got.TrustedProxies != nil {
		t.Errorf("Load() defaults = %+v", got)
	}
}
