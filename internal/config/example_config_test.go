package config

import "testing"

func TestExampleConfigParsesAndValidates(t *testing.T) {
	cfg, err := Load("../../deploy/config.example.toml")
	if err != nil {
		t.Fatalf("deploy/config.example.toml must load and validate: %v", err)
	}
	// The shipped example must not hand out an unlimited server.
	if cfg.MaxItemSize <= 0 {
		t.Error("example config leaves max_item_size unlimited")
	}
	if cfg.Quota.DefaultMaxTotalSize <= 0 {
		t.Error("example config leaves the per-user quota unlimited")
	}
	tm, err := cfg.ListenerTimeouts()
	if err != nil {
		t.Fatal(err)
	}
	if tm.Idle <= 0 || tm.Read <= 0 || tm.MaxConns <= 0 {
		t.Errorf("example config leaves a listener bound unset: %+v", tm)
	}
	if cfg.MaxRequestSize < cfg.MaxItemSize {
		t.Errorf("max_request_size (%d) is below max_item_size (%d): large items would be rejected by the body cap",
			cfg.MaxRequestSize, cfg.MaxItemSize)
	}
}
