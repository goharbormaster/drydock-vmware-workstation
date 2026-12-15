package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

func TestVMPathMatchesName(t *testing.T) {
	seg := string(filepath.Separator) + "demo" + string(filepath.Separator)
	join := func(parts ...string) string { return filepath.Join(parts...) }

	tests := []struct {
		name    string
		path    string
		cluster string
		match   string
		want    bool
	}{
		{
			"exact dir match in cluster",
			join("Shared VMs", "demo", "demo-cp-01.k8s.local", "demo-cp-01.k8s.local.vmx"),
			seg, "demo-cp-01.k8s.local", true,
		},
		{
			"substring must not match longer name",
			join("Shared VMs", "demo", "demo-worker-011", "demo-worker-011.vmx"),
			seg, "demo-worker-01", false,
		},
		{
			"template prefix must not match",
			join("Virtual Machines", "ubuntu-template", "ubuntu-template.vmx"),
			"", "ubuntu", false,
		},
		{
			"exact template match without cluster",
			join("Virtual Machines", "ubuntu", "ubuntu.vmx"),
			"", "ubuntu", true,
		},
		{
			"wrong cluster segment",
			join("Shared VMs", "other", "demo-cp-01", "demo-cp-01.vmx"),
			seg, "demo-cp-01", false,
		},
		{
			"stem-only match (dir renamed)",
			join("somewhere", "random-dir", "myvm.vmx"),
			"", "myvm", true,
		},
		{
			"empty name never matches",
			join("a", "b", "b.vmx"),
			"", "", false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vmPathMatchesName(tt.path, tt.cluster, tt.match); got != tt.want {
				// Paths in failures: normalize separators for readability.
				t.Errorf("vmPathMatchesName(%q, %q, %q) = %v, want %v",
					strings.ReplaceAll(tt.path, "\\", "/"), tt.cluster, tt.match, got, tt.want)
			}
		})
	}
}

func testVMwareInitConfig(settings map[string]string) model.PluginConfig {
	return model.PluginConfig{
		Conn: map[string]string{
			"baseURL":  "http://127.0.0.1:8697",
			"username": "vmuser",
			"password": "vmpass",
		},
		Settings: settings,
	}
}

func TestInitParsesPluginSettings(t *testing.T) {
	c := &VMwareWorkstationClient{}
	err := c.Init(testVMwareInitConfig(map[string]string{
		"operationTimeoutSeconds": "42",
		"ipLookupTimeoutSeconds":  "90",
		"ipPollIntervalSeconds":   "7",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.operationTimeout != 42*time.Second {
		t.Errorf("operationTimeout = %v, want 42s", c.operationTimeout)
	}
	if c.httpClient == nil || c.httpClient.Timeout != 42*time.Second {
		t.Errorf("http client timeout = %v, want 42s", c.httpClient)
	}
	if c.ipLookupTimeoutDuration() != 90*time.Second {
		t.Errorf("ipLookupTimeout = %v, want 90s", c.ipLookupTimeoutDuration())
	}
	if c.ipPollIntervalDuration() != 7*time.Second {
		t.Errorf("ipPollInterval = %v, want 7s", c.ipPollIntervalDuration())
	}
}

func TestInitPluginSettingsFallbacks(t *testing.T) {
	// Unset settings -> declared defaults.
	c := &VMwareWorkstationClient{}
	if err := c.Init(testVMwareInitConfig(nil)); err != nil {
		t.Fatal(err)
	}
	if c.operationTimeoutDuration() != defaultOperationTimeout ||
		c.ipLookupTimeoutDuration() != defaultIPLookupTimeout ||
		c.ipPollIntervalDuration() != ipPollInterval {
		t.Errorf("defaults not applied: op=%v ip=%v poll=%v",
			c.operationTimeoutDuration(), c.ipLookupTimeoutDuration(), c.ipPollIntervalDuration())
	}

	// Invalid values (non-numeric / non-positive) keep defaults.
	c2 := &VMwareWorkstationClient{}
	if err := c2.Init(testVMwareInitConfig(map[string]string{
		"operationTimeoutSeconds": "abc",
		"ipLookupTimeoutSeconds":  "-5",
		"ipPollIntervalSeconds":   "0",
	})); err != nil {
		t.Fatal(err)
	}
	if c2.operationTimeoutDuration() != defaultOperationTimeout ||
		c2.ipLookupTimeoutDuration() != defaultIPLookupTimeout ||
		c2.ipPollIntervalDuration() != ipPollInterval {
		t.Errorf("invalid settings must fall back to defaults: op=%v ip=%v poll=%v",
			c2.operationTimeoutDuration(), c2.ipLookupTimeoutDuration(), c2.ipPollIntervalDuration())
	}

	// Zero-value client (no Init) also resolves to defaults.
	zero := &VMwareWorkstationClient{}
	if zero.operationTimeoutDuration() != defaultOperationTimeout {
		t.Error("zero client must resolve default operation timeout")
	}
}

func TestSettingsSchemaDeclared(t *testing.T) {
	schema, err := (&VMwareWorkstationClient{}).GetSettingsSchema()
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, f := range schema {
		keys[f.Key] = true
		if f.Default == "" {
			t.Errorf("setting %q has no default", f.Key)
		}
	}
	for _, want := range []string{"operationTimeoutSeconds", "ipLookupTimeoutSeconds", "ipPollIntervalSeconds"} {
		if !keys[want] {
			t.Errorf("settings schema missing %q (have %v)", want, keys)
		}
	}
}
