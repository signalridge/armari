package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoteSettingsValidation(t *testing.T) {
	validTLS := RemoteSettings{
		Enabled:      true,
		Listen:       "0.0.0.0:8443",
		PublicURL:    "https://armari.example.com",
		TLSCert:      "/etc/armari/cert.pem",
		TLSKey:       "/etc/armari/key.pem",
		WebUIEnabled: true,
	}
	if err := validTLS.Validate(); err != nil {
		t.Fatalf("validTLS.Validate() failed: %v", err)
	}

	validProxy := RemoteSettings{
		Enabled:        true,
		Listen:         "127.0.0.1:8443",
		PublicURL:      "https://armari.tailnet.ts.net",
		TrustedProxies: []string{"127.0.0.1/32", "::1"},
		WebUIEnabled:   true,
	}
	if err := validProxy.Validate(); err != nil {
		t.Fatalf("validProxy.Validate() failed: %v", err)
	}

	cases := []struct {
		name string
		cfg  RemoteSettings
	}{
		{
			name: "enabled without listen",
			cfg: RemoteSettings{
				Enabled:   true,
				PublicURL: "https://armari.example.com",
				TLSCert:   "/etc/armari/cert.pem",
				TLSKey:    "/etc/armari/key.pem",
			},
		},
		{
			name: "enabled without public_url",
			cfg: RemoteSettings{
				Enabled: true,
				Listen:  "0.0.0.0:8443",
				TLSCert: "/etc/armari/cert.pem",
				TLSKey:  "/etc/armari/key.pem",
			},
		},
		{
			name: "plaintext non-loopback rejected",
			cfg: RemoteSettings{
				Enabled:   true,
				Listen:    "0.0.0.0:8443",
				PublicURL: "https://armari.example.com",
			},
		},
		{
			name: "plaintext loopback without trusted_proxies rejected",
			cfg: RemoteSettings{
				Enabled:   true,
				Listen:    "127.0.0.1:8443",
				PublicURL: "https://armari.example.com",
			},
		},
		{
			name: "public_url with path prefix rejected",
			cfg: RemoteSettings{
				Enabled:        true,
				Listen:         "127.0.0.1:8443",
				PublicURL:      "https://armari.example.com/armari",
				TrustedProxies: []string{"127.0.0.1/32"},
			},
		},
		{
			name: "public_url http non-loopback rejected",
			cfg: RemoteSettings{
				Enabled:   true,
				Listen:    "0.0.0.0:8443",
				PublicURL: "http://armari.example.com",
				TLSCert:   "/etc/armari/cert.pem",
				TLSKey:    "/etc/armari/key.pem",
			},
		},
		{
			name: "partial tls cert without key rejected",
			cfg: RemoteSettings{
				Enabled:        true,
				Listen:         "127.0.0.1:8443",
				PublicURL:      "https://armari.example.com",
				TLSCert:        "/etc/armari/cert.pem",
				TrustedProxies: []string{"127.0.0.1/32"},
			},
		},
		{
			name: "invalid trusted_proxies cidr rejected",
			cfg: RemoteSettings{
				Enabled:        true,
				Listen:         "127.0.0.1:8443",
				PublicURL:      "https://armari.example.com",
				TrustedProxies: []string{"not-an-ip"},
			},
		},
		{
			name: "port zero rejected in config",
			cfg: RemoteSettings{
				Enabled:        true,
				Listen:         "127.0.0.1:0",
				PublicURL:      "https://armari.example.com",
				TrustedProxies: []string{"127.0.0.1/32"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRemoteConfigSecuritySectionFailClosed(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[ui]
theme = "dark"
[remote]
enabled = true
listen = "0.0.0.0:8443"
public_url = "https://armari.example.com"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open should isolate invalid security section rather than fail completely: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	snap := mgr.Snapshot()
	if snap.Capabilities.RemoteAllowed || snap.Config.Remote.Enabled {
		t.Fatalf("expected remote capability disabled fail-closed, got cap=%+v remote=%+v", snap.Capabilities, snap.Config.Remote)
	}
	if snap.Config.UI.Theme != "dark" {
		t.Fatalf("unrelated UI section should still load, got %+v", snap.Config.UI)
	}
}

func TestRemoteWildcardTrustedProxyRejected(t *testing.T) {
	for _, raw := range []string{"0.0.0.0/0", "::/0", "::ffff:0.0.0.0/0", "0.0.0.0", "::", "0.0.0.0/8"} {
		if _, err := ParseTrustedProxy(raw); err == nil {
			t.Fatalf("ParseTrustedProxy(%q) succeeded, want wildcard/unspecified error", raw)
		}
		cfg := RemoteSettings{
			Enabled:        true,
			Listen:         "0.0.0.0:8443",
			PublicURL:      "https://armari.example.com",
			TrustedProxies: []string{raw},
		}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("RemoteSettings.Validate() allowed wildcard trusted_proxies=%q", raw)
		}
	}
}

func TestRemoteConfigCloneAndSecurityRevocationOnPartialReload(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[ui]
theme = "dark"
[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	snap1 := mgr.Snapshot()
	if !snap1.Config.Remote.Enabled || len(snap1.Config.Remote.TrustedProxies) != 1 {
		t.Fatalf("unexpected initial remote config: %+v", snap1.Config.Remote)
	}
	// Mutating Snapshot().Config.Remote.TrustedProxies must not mutate Manager internals.
	snap1.Config.Remote.TrustedProxies[0] = "198.51.100.1/32"
	if got := mgr.Snapshot().Config.Remote.TrustedProxies[0]; got != "127.0.0.1/32" {
		t.Fatalf("Snapshot TrustedProxies aliased internal slice: got %q", got)
	}

	// Revoke [remote] enabled=false alongside a broken [ui] value -> partial reload
	// must apply security-section shutdown immediately.
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[ui]
theme = "not-a-valid-theme"
[remote]
enabled = false
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	snap2, _ := mgr.Reload(t.Context())
	if snap2.Config.Remote.Enabled {
		t.Fatalf("expected remote.enabled=false revocation to apply despite invalid [ui]")
	}

	// Introducing invalid [remote] alongside invalid [ui] must also disable remote fail-closed.
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[ui]
theme = "not-a-valid-theme"
[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["0.0.0.0/0"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	snap3, _ := mgr.Reload(t.Context())
	if snap3.Capabilities.RemoteAllowed || snap3.Config.Remote.Enabled {
		t.Fatalf("expected broken [remote] on partial reload to fail-closed, got cap=%+v remote=%+v", snap3.Capabilities, snap3.Config.Remote)
	}
}
