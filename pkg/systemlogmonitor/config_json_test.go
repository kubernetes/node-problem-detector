/*
Copyright 2026 The Kubernetes Authors All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package systemlogmonitor

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"

	"k8s.io/node-problem-detector/pkg/types"
)

// canonicalJSON reformats src into the canonical format for shipped configs: 2-space indent and a
// trailing newline. json.Indent only normalizes whitespace, so key order and values are preserved.
func canonicalJSON(src []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, bytes.TrimSpace(src), "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// TestShippedConfigs verifies that every JSON file shipped in the config/ directory parses with
// encoding/json, the same way the monitors load them at startup, and that it is written in the
// canonical format. The parse check catches trailing commas, UTF-8 BOMs and other syntax errors
// that would make NPD fail to start with the config. The format check keeps diffs in PRs minimal.
// Run `make fmt-configs` to rewrite nonconforming files in the canonical format.
func TestShippedConfigs(t *testing.T) {
	configDir := filepath.Join("..", "..", "config")
	// Match shipped configs at the top level and one directory down (e.g. config/exporter,
	// config/guestosconfig); both are loaded via encoding/json and can crash NPD if malformed.
	var configs []string
	for _, pattern := range []string{"*.json", filepath.Join("*", "*.json")} {
		matches, err := filepath.Glob(filepath.Join(configDir, pattern))
		if err != nil {
			t.Fatalf("failed to glob config files: %v", err)
		}
		configs = append(configs, matches...)
	}
	if len(configs) == 0 {
		t.Fatal("no config files found in config/ directory")
	}
	for _, config := range configs {
		t.Run(filepath.Base(config), func(t *testing.T) {
			data, err := os.ReadFile(config)
			if err != nil {
				t.Fatalf("failed to read %q: %v", config, err)
			}
			var parsed interface{}
			if err := json.Unmarshal(data, &parsed); err != nil {
				t.Fatalf("failed to parse %q: %v", config, err)
			}
			canonical, err := canonicalJSON(data)
			if err != nil {
				t.Fatalf("failed to reformat %q: %v", config, err)
			}
			if bytes.Equal(data, canonical) {
				return
			}
			if os.Getenv("UPDATE_EXPECTED") != "" {
				if err := os.WriteFile(config, canonical, 0o644); err != nil {
					t.Fatalf("failed to rewrite %q: %v", config, err)
				}
				t.Logf("rewrote %q in the canonical format", config)
				return
			}
			assert.Equal(t, string(canonical), string(data),
				"%q is not in the canonical format (2-space indent, trailing newline); "+
					"run `make fmt-configs` to rewrite it",
				config)
		})
	}
}

func TestKernelMonitorArpCacheOverflowRule(t *testing.T) {
	const sampleLog = "neighbour: arp_cache: neighbor table overflow!"
	for _, filename := range []string{"kernel-monitor.json", "kernel-monitor-filelog.json"} {
		t.Run(filename, func(t *testing.T) {
			path := filepath.Join("..", "..", "config", filename)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("failed to read %q: %v", path, err)
			}
			var cfg MonitorConfig
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatalf("failed to unmarshal %q into MonitorConfig: %v", path, err)
			}
			var matched bool
			for _, rule := range cfg.Rules {
				if rule.Reason != "ArpCacheOverflow" {
					continue
				}
				assert.Equal(t, types.Temp, rule.Type, "ArpCacheOverflow rule must be temporary")
				re, err := regexp.Compile(rule.Pattern)
				if err != nil {
					t.Fatalf("invalid regex %q: %v", rule.Pattern, err)
				}
				assert.True(t, re.MatchString(sampleLog), "pattern %q should match %q", rule.Pattern, sampleLog)
				assert.False(t, re.MatchString("unrelated kernel message"), "pattern %q should not match unrelated log", rule.Pattern)
				matched = true
			}
			assert.True(t, matched, "expected ArpCacheOverflow rule in %s", filename)
		})
	}
}

func TestKernelMonitorSoftLockupRule(t *testing.T) {
	for _, filename := range []string{"kernel-monitor.json", "kernel-monitor-filelog.json"} {
		t.Run(filename, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "config", filename))
			if err != nil {
				t.Fatal(err)
			}
			var cfg MonitorConfig
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			for _, rule := range cfg.Rules {
				if rule.Reason != "SoftLockup" {
					continue
				}
				assert.Equal(t, types.Temp, rule.Type)
				pattern, err := CompilePattern(rule.Pattern)
				if err != nil {
					t.Fatal(err)
				}
				assert.True(t, pattern.regexp.MatchString("watchdog: BUG: soft lockup - CPU#12 stuck for 26s! [kworker/12:1:1234]"))
				assert.False(t, pattern.regexp.MatchString("watchdog: Watchdog detected hard LOCKUP on cpu 12"))
				return
			}
			t.Fatal("missing SoftLockup rule")
		})
	}
}
