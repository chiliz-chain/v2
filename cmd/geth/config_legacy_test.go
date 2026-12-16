package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
)

// Chiliz: a config.toml dumped by 2.10.x (before the BSC v1.8.1 sync) must still
// load. These are the three fields such a dump carries that the sync removed or
// retyped; each one alone used to stop geth at startup.
func TestLoadConfigFromBeforeV181Sync(t *testing.T) {
	for _, tc := range []struct {
		name      string
		toml      string
		wantRange uint64
	}{
		{name: "removed opcode optimizer", toml: "[Eth]\nEnableOpcodeOptimizing = false\n", wantRange: 5000},
		{name: "removed reannounce time", toml: "[Eth.TxPool]\nReannounceTime = 315360000000000000\n", wantRange: 5000},
		{name: "bool range limit false", toml: "[Eth]\nRangeLimit = false\n", wantRange: 5000},
		{name: "bool range limit true", toml: "[Eth]\nRangeLimit = true # old on/off cap\n", wantRange: 5000},
		{name: "numeric range limit is kept", toml: "[Eth]\nRangeLimit = 0\n", wantRange: 0},
		{name: "node bool range limit is untouched", toml: "[Eth]\n[Node]\nRangeLimit = true\n", wantRange: 5000},
		{
			name:      "all three together",
			toml:      "[Eth]\nRangeLimit = false\nEnableOpcodeOptimizing = false\n\n[Eth.TxPool]\nReannounceTime = 315360000000000000\n",
			wantRange: 5000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := gethConfig{Eth: ethconfig.Defaults}
			if err := loadConfig(path, &cfg); err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.Eth.RangeLimit != tc.wantRange {
				t.Errorf("Eth.RangeLimit = %d, want %d", cfg.Eth.RangeLimit, tc.wantRange)
			}
		})
	}
}

// Blanking the old line must not shift the line numbers in a later decode error.
func TestLoadConfigLegacyRangeLimitKeepsLineNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[Eth]\nRangeLimit = false\nNoSuchField = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := gethConfig{Eth: ethconfig.Defaults}
	err := loadConfig(path, &cfg)
	if err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("err = %v, want an error on line 3", err)
	}
}
