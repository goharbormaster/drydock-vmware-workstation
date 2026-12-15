package main

import (
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// Fallback defaults for the operator-editable plugin settings below
// (Settings -> Drydocks). Values come from PluginConfig.Settings at
// Init; these constants apply when a setting is unset or invalid.
const (
	mediaTypeVMwareJSON     = "application/vnd.vmware.vmw.rest-v1+json"
	ipPollInterval          = 3 * time.Second
	defaultOperationTimeout = 5 * time.Minute
	defaultIPLookupTimeout  = 2 * time.Minute
)

const (
	PowerOn       PowerState = "on"
	PowerOff      PowerState = "off"
	PowerShutdown PowerState = "shutdown"
	PowerSuspend  PowerState = "suspend"
	PowerPause    PowerState = "pause"
	PowerUnpause  PowerState = "unpause"
)

const (
	NetworkBridged  NetworkType = "bridged"
	NetworkNAT      NetworkType = "nat"
	NetworkHostOnly NetworkType = "hostonly"
	NetworkCustom   NetworkType = "custom"
)

var ConnectionSchema = []model.ConnFieldSchema{
	{
		Key:         "baseURL",
		Hint:        "vmREST API base URL of VMware Workstation, e.g. http://127.0.0.1:8697.",
		Label:       "vmrest URL",
		Labels:      map[string]string{"en": "vmrest URL"},
		Type:        "text",
		Placeholder: "http://127.0.0.1:8697",
		Default:     "http://127.0.0.1:8697",
		Required:    true,
	},
	{
		Key:         "username",
		Hint:        "Account name for API sign-in (needs VM provisioning rights).",
		Label:       "vmrest Username",
		Labels:      map[string]string{"en": "vmrest Username"},
		Type:        "text",
		Placeholder: "Username",
		Required:    true,
	},
	{
		Key:      "password",
		Hint:     "Password for the account above (stored write-only, never shown back).",
		Label:    "vmrest Password",
		Labels:   map[string]string{"en": "vmrest Password"},
		Type:     "password",
		Required: true,
	},
}

// SettingsSchema declares the plugin settings editable in
// Settings -> Drydocks (delivered via PluginConfig.Settings at Init).
var SettingsSchema = []model.SettingsFieldSchema{
	{
		Key:          "operationTimeoutSeconds",
		Hint:         "Per-operation API timeout in seconds (create/start/stop/delete and status polling). Raise it on slow networks.",
		Label:        "Operation timeout (seconds)",
		Labels:       map[string]string{"en": "Operation timeout (seconds)"},
		Type:         "number",
		Placeholder:  "300",
		Default:      "300",
		Description:  "Per-operation vmrest timeout (clone, power on/off, delete, HTTP client).",
		Descriptions: map[string]string{"en": "Per-operation vmrest timeout (clone, power on/off, delete, HTTP client)."},
	},
	{
		Key:          "ipLookupTimeoutSeconds",
		Hint:         "How long to wait for the VM IP address to appear after boot, in seconds.",
		Label:        "IP lookup timeout (seconds)",
		Labels:       map[string]string{"en": "IP lookup timeout (seconds)"},
		Type:         "number",
		Placeholder:  "120",
		Default:      "120",
		Description:  "Overall budget for GetVMIP while waiting for a guest DHCP address.",
		Descriptions: map[string]string{"en": "Overall budget for GetVMIP while waiting for a guest DHCP address."},
	},
	{
		Key:          "ipPollIntervalSeconds",
		Hint:         "Delay between IP address polls while waiting for the VM to report an address, in seconds.",
		Label:        "IP poll interval (seconds)",
		Labels:       map[string]string{"en": "IP poll interval (seconds)"},
		Type:         "number",
		Placeholder:  "3",
		Default:      "3",
		Description:  "Delay between vmrest IP polls during IP lookup.",
		Descriptions: map[string]string{"en": "Delay between vmrest IP polls during IP lookup."},
	},
}

// AdditionalSchema declares deployment-wide additional fields. The
// disk controller type moved to the per-node schema (per-disk
// "controllerType" in Disk.DiskConfig); a legacy deployment-wide
// additional.disksControllerType value is still honored as the
// fallback when a disk carries no per-disk controller type.
var AdditionalSchema = []model.AdditionalFieldSchema{
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "maxConcurrentVMOperations",
			Hint:        "How many VM operations this drydock may run in parallel (1 = sequential, safest on small hosts).",
			Label:       "Max concurrent VM operations",
			Labels:      map[string]string{"en": "Max concurrent VM operations"},
			Type:        "number",
			Placeholder: "1",
			Default:     "1",
		},
	},
}

// PerNodeSchema declares fields rendered per disk / per network
// interface in the host UI; values arrive in Disk.DiskConfig /
// Network.NetworkConfig by key.
var PerNodeSchema = []model.PerNodeFieldSchema{
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:      "controllerType",
			Hint:     "Disk controller type applied per disk (e.g. lsilogic, scsi, sata, nvme) \u2014 the guest must support it.",
			Label:    "Disks Controller Type",
			Labels:   map[string]string{"en": "Disks Controller Type"},
			Type:     "select",
			Default:  "lsilogic",
			Required: true,
		},
		Options: []string{"lsilogic", "buslogic", "pvscsi"},
		Target:  model.PerNodeTargetDisk,
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:     "type",
			Hint:    "Network adapter type for this interface (e.g. e1000e or vmxnet3).",
			Label:   "Network type",
			Labels:  map[string]string{"en": "Network type"},
			Type:    "select",
			Default: "nat",
		},
		Options: []string{"bridged", "nat", "hostonly", "custom"},
		Target:  model.PerNodeTargetNetwork,
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "vmnet",
			Hint:        "VMware virtual network (vmnet) for this interface, e.g. vmnet8.",
			Label:       "VMnet",
			Labels:      map[string]string{"en": "VMnet"},
			Type:        "text",
			Placeholder: "vmnet0",
		},
		Target: model.PerNodeTargetNetwork,
	},
}
