package config

import "testing"

func TestX11DefaultsAndOverrides(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := getDefaultConfig()
	if !cfg.EnableX11Forward {
		t.Fatal("X11 forwarding should default to enabled")
	}
	t.Setenv("ENABLE_X11_FORWARD", "false")
	loadConfigFromEnv(&cfg)
	if cfg.EnableX11Forward {
		t.Fatal("X11 forwarding could not be disabled")
	}
}
