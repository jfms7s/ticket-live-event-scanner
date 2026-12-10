package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("REQUEST_DELAY_MS", "")
	t.Setenv("USER_AGENT", "")
	t.Setenv("TICKETLINE_HUB_PAGES", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestDelayMS != 1500 {
		t.Errorf("RequestDelayMS = %d, want the 1500 default", cfg.RequestDelayMS)
	}
	if !strings.HasPrefix(cfg.UserAgent, "ticket-live-event-scanner/") {
		t.Errorf("UserAgent = %q, want the identifying default", cfg.UserAgent)
	}
	if len(cfg.HubPages) != 0 {
		t.Errorf("HubPages = %v, want none by default", cfg.HubPages)
	}
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("REQUEST_DELAY_MS", "250")
	t.Setenv("USER_AGENT", "test-agent/1.0")
	t.Setenv("TICKETLINE_HUB_PAGES", "a-1,b-2")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestDelayMS != 250 || cfg.UserAgent != "test-agent/1.0" || !reflect.DeepEqual(cfg.HubPages, []string{"a-1", "b-2"}) {
		t.Errorf("cfg = %+v, want the environment's values", cfg)
	}
}

func TestLoadRejectsAMalformedDelay(t *testing.T) {
	t.Setenv("REQUEST_DELAY_MS", "soon")
	if _, err := Load(); err == nil {
		t.Error("Load accepted REQUEST_DELAY_MS=soon, want an error")
	}
}
