package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMVCBroadcastVersionGuardDefaults(t *testing.T) {
	var guard MVCBroadcastVersionGuardConfig
	if got := guard.EffectiveMode(); got != MVCBroadcastVersionGuardModeOff {
		t.Fatalf("default EffectiveMode() = %q, want %q", got, MVCBroadcastVersionGuardModeOff)
	}
	if got := guard.EffectiveMinVersion(); got != DefaultMVCBroadcastMinVersion {
		t.Fatalf("default EffectiveMinVersion() = %d, want %d", got, DefaultMVCBroadcastMinVersion)
	}
}

func TestMVCBroadcastVersionGuardEffectiveValues(t *testing.T) {
	tests := []struct {
		name           string
		cfg            MVCBroadcastVersionGuardConfig
		wantMode       string
		wantMinVersion int32
	}{
		{
			name:           "warn with negative min version defaults to 10",
			cfg:            MVCBroadcastVersionGuardConfig{Mode: " WARN ", MinVersion: -5},
			wantMode:       MVCBroadcastVersionGuardModeWarn,
			wantMinVersion: 10,
		},
		{
			name:           "enforce with explicit min version",
			cfg:            MVCBroadcastVersionGuardConfig{Mode: "enforce", MinVersion: 12},
			wantMode:       MVCBroadcastVersionGuardModeEnforce,
			wantMinVersion: 12,
		},
		{
			name:           "unknown mode falls back to off",
			cfg:            MVCBroadcastVersionGuardConfig{Mode: "invalid", MinVersion: 0},
			wantMode:       MVCBroadcastVersionGuardModeOff,
			wantMinVersion: 10,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectiveMode(); got != tc.wantMode {
				t.Fatalf("EffectiveMode() = %q, want %q", got, tc.wantMode)
			}
			if got := tc.cfg.EffectiveMinVersion(); got != tc.wantMinVersion {
				t.Fatalf("EffectiveMinVersion() = %d, want %d", got, tc.wantMinVersion)
			}
		})
	}
}

func TestMVCBroadcastVersionGuardYAMLAndWalletPropagation(t *testing.T) {
	t.Run("top-level guard propagates to wallet when wallet guard unset", func(t *testing.T) {
		var cfg Config
		raw := []byte(`
mvc_broadcast_version_guard:
  mode: "warn"
  min_version: 10
wallet:
  enabled: true
`)
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("yaml.Unmarshal: %v", err)
		}
		ensureWalletChainConfig(&cfg)

		if cfg.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeWarn {
			t.Fatalf("top-level mode = %q, want warn", cfg.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeWarn {
			t.Fatalf("wallet mode = %q, want warn", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion() != 10 {
			t.Fatalf("wallet min_version = %d, want 10", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion())
		}
	})

	t.Run("explicit wallet guard overrides top-level guard", func(t *testing.T) {
		var cfg Config
		raw := []byte(`
mvc_broadcast_version_guard:
  mode: "enforce"
  min_version: 10
wallet:
  enabled: true
  mvc_broadcast_version_guard:
    mode: "warn"
    min_version: 11
`)
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("yaml.Unmarshal: %v", err)
		}
		ensureWalletChainConfig(&cfg)

		if cfg.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeEnforce {
			t.Fatalf("top-level mode = %q, want enforce", cfg.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeWarn {
			t.Fatalf("wallet mode = %q, want warn", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion() != 11 {
			t.Fatalf("wallet min_version = %d, want 11", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion())
		}
	})

	t.Run("standalone wallet guard works without top-level guard", func(t *testing.T) {
		var cfg Config
		raw := []byte(`
wallet:
  enabled: true
  mvc_broadcast_version_guard:
    mode: "enforce"
`)
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("yaml.Unmarshal: %v", err)
		}
		ensureWalletChainConfig(&cfg)

		if cfg.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeOff {
			t.Fatalf("top-level mode = %q, want off", cfg.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode() != MVCBroadcastVersionGuardModeEnforce {
			t.Fatalf("wallet mode = %q, want enforce", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMode())
		}
		if cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion() != 10 {
			t.Fatalf("wallet min_version = %d, want 10", cfg.Wallet.MVCBroadcastVersionGuard.EffectiveMinVersion())
		}
	})
}
