package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

func (c *VMwareWorkstationClient) CreateVM(cfg model.CreateVMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.operationTimeoutDuration())
	defer cancel()

	if !cfg.Force {
		if existingID, err := c.findVMID(ctx, cfg.ClusterName, cfg.Name); err == nil && existingID != "" {
			slog.Info("VM already exists and force=false, resuming it",
				"cluster", cfg.ClusterName,
				"name", cfg.Name,
				"id", existingID,
			)
			return c.resumeExistingVM(ctx, existingID, "", cfg)
		}
	} else if err := c.ensureCleanSlot(ctx, cfg.VMArgs, true); err != nil {
		return err
	}

	slog.Info("searching for template VM", "template", cfg.Template)
	parentID, err := c.findVMID(ctx, "", cfg.Template)
	if err != nil {
		return fmt.Errorf("template lookup failed for %q on %q via %q: %w", cfg.Template, c.baseURL, c.username, err)
	}
	slog.Info("found template VM", "template", cfg.Template, "id", parentID)

	newVM, resumed, err := c.cloneWithRecovery(ctx, parentID, cfg)
	if err != nil {
		return err
	}
	if resumed {
		// Adopted an existing shared-folder VM after a clone conflict.
		// The attempt that created it may have died part-way through
		// configuration, so reconcile idempotently (mirrors the
		// force=false pre-check path).
		slog.Info("resuming existing VM and reconciling configuration", "cluster", cfg.ClusterName, "name", cfg.Name, "id", newVM.ID)
		return c.resumeExistingVM(ctx, newVM.ID, newVM.Path, cfg)
	}
	slog.Info("created and registered VM", "cluster", cfg.ClusterName, "id", newVM.ID, "path", newVM.Path)

	if err := c.updateHardware(ctx, newVM.ID, cfg.CPU, cfg.RAM); err != nil {
		return fmt.Errorf("failed to update hardware: %w", err)
	}
	slog.Info("configured VM hardware", "id", newVM.ID, "vcpus", cfg.CPU, "ram_mb", cfg.RAM)

	if err := c.applyConfiguredNetworks(ctx, newVM.ID, cfg.Networks); err != nil {
		return fmt.Errorf("failed to update network adapter: %w", err)
	}
	slog.Info("configured network adapters", "id", newVM.ID, "count", len(cfg.Networks))

	if err := regenerateVMMACAndUUID(newVM.Path); err != nil {
		return fmt.Errorf("failed to regenerate VM MAC/UUID: %w", err)
	}
	slog.Info("regenerated unique MAC and UUID in .vmx", "id", newVM.ID, "path", newVM.Path)

	if len(cfg.Disks) > 0 {
		if err := c.AttachConfiguredDisks(ctx, newVM.ID, newVM.Path, cfg.Disks, c.additionalConfig["disksControllerType"]); err != nil {
			return fmt.Errorf("attaching configured disks: %w", err)
		}
		slog.Info("attached configured disks", "id", newVM.ID, "count", len(cfg.Disks))
	}

	if err := c.setPowerState(ctx, newVM.ID, PowerOn); err != nil {
		return fmt.Errorf("failed to power on VM: %w", err)
	}
	slog.Info("VM is now running", "cluster", cfg.ClusterName, "name", cfg.Name, "id", newVM.ID)

	return nil
}

// resumeExistingVM continues a previous partial CreateVM attempt on
// an existing VM, idempotently:
//
//   - running (or state unqueryable / not fully powered off, e.g.
//     suspended): configuration is normally NOT touched —
//     declarative PUTs are unsafe there; just ensure it ends up
//     running. Exception: configured disks that were never
//     attached (e.g. added to the pool config after the VM was
//     created) force a power cycle — graceful shutdown, attach,
//     reconcile while off, then power on — because the guest-side
//     disk preparation cannot find an unattached disk.
//   - powered off: re-apply hardware and NIC (declarative PUTs),
//     regenerate MAC/UUID only when the .vmx does not already carry
//     our static identity, ensure configured disks are attached
//     (params compared and completed, files reused), then power on.
//
// This makes a rerun after a failure at any step (clone, hardware,
// NIC, MAC, disks, power) converge instead of skipping straight to
// power-on with half-applied configuration.
func (c *VMwareWorkstationClient) resumeExistingVM(ctx context.Context, vmID, vmxPath string, cfg model.CreateVMArgs) error {
	rawState, err := c.getRawPowerState(ctx, vmID)
	if err != nil {
		slog.Warn("could not query power state of existing VM, skipping reconfiguration",
			"cluster", cfg.ClusterName, "name", cfg.Name, "id", vmID, "error", err)
		return c.ensureVMRunning(ctx, vmID, cfg.Name)
	}
	if rawState != "poweredoff" {
		missing, err := c.missingConfiguredDisks(ctx, vmID, cfg.Disks)
		if err != nil {
			slog.Warn("could not verify disk attachments of existing VM, skipping reconfiguration",
				"cluster", cfg.ClusterName, "name", cfg.Name, "id", vmID, "error", err)
			return c.ensureVMRunning(ctx, vmID, cfg.Name)
		}
		if len(missing) == 0 {
			slog.Info("existing VM is not powered off, skipping reconfiguration",
				"cluster", cfg.ClusterName, "name", cfg.Name, "id", vmID, "state", rawState)
			return c.ensureVMRunning(ctx, vmID, cfg.Name)
		}
		slog.Info("existing VM is missing configured disks; powering off to attach them",
			"cluster", cfg.ClusterName, "name", cfg.Name, "id", vmID, "state", rawState, "missing", missing)
		if err := c.powerOffAndWait(ctx, vmID); err != nil {
			return fmt.Errorf("powering off VM %q to attach configured disks %v: %w", cfg.Name, missing, err)
		}
		// Fall through to the powered-off reconciliation below.
	}

	if vmxPath == "" {
		var err error
		vmxPath, err = c.getVMPath(ctx, vmID)
		if err != nil {
			return fmt.Errorf("resolving existing VM path: %w", err)
		}
	}

	slog.Info("reconciling configuration of existing VM", "cluster", cfg.ClusterName, "name", cfg.Name, "id", vmID)

	if err := c.updateHardware(ctx, vmID, cfg.CPU, cfg.RAM); err != nil {
		return fmt.Errorf("failed to update hardware: %w", err)
	}
	if err := c.applyConfiguredNetworks(ctx, vmID, cfg.Networks); err != nil {
		return fmt.Errorf("failed to update network adapter: %w", err)
	}

	regenerated, err := vmxMACAlreadyRegenerated(vmxPath)
	if err != nil {
		return fmt.Errorf("checking VM MAC/UUID state: %w", err)
	}
	if regenerated {
		slog.Info("VM MAC/UUID already regenerated, keeping it", "id", vmID)
	} else if err := regenerateVMMACAndUUID(vmxPath); err != nil {
		return fmt.Errorf("failed to regenerate VM MAC/UUID: %w", err)
	}

	if len(cfg.Disks) > 0 {
		if err := c.AttachConfiguredDisks(ctx, vmID, vmxPath, cfg.Disks, c.additionalConfig["disksControllerType"]); err != nil {
			return fmt.Errorf("attaching configured disks: %w", err)
		}
		slog.Info("attached configured disks", "id", vmID, "count", len(cfg.Disks))
	}

	return c.ensureVMRunning(ctx, vmID, cfg.Name)
}

// missingConfiguredDisks returns the file names of configured disks
// that have no attachment slot on the VM yet.
func (c *VMwareWorkstationClient) missingConfiguredDisks(ctx context.Context, vmID string, disks []model.Disk) ([]string, error) {
	var missing []string
	for i, disk := range disks {
		name := resolveDiskFileName(disk, i)
		_, found, err := c.findDiskSlotByFileName(ctx, vmID, name)
		if err != nil {
			return nil, fmt.Errorf("checking attachment of disk %q: %w", name, err)
		}
		if !found {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// powerOffAndWait gracefully shuts the guest down (hard power-off
// fallback, mirroring StopVM) and waits until vmrest reports the
// VM fully powered off.
func (c *VMwareWorkstationClient) powerOffAndWait(ctx context.Context, vmID string) error {
	if err := c.setPowerState(ctx, vmID, PowerShutdown); err != nil {
		slog.Warn("graceful guest shutdown failed, falling back to hard power off",
			"id", vmID, "error", err)
		if err := c.setPowerState(ctx, vmID, PowerOff); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		state, err := c.getRawPowerState(ctx, vmID)
		if err == nil && state == "poweredoff" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// applyConfiguredNetworks configures NICs from the per-node network
// list (type/vmnet from each NetworkConfig). With no networks
// configured it preserves the historical single NAT adapter.
func (c *VMwareWorkstationClient) applyConfiguredNetworks(ctx context.Context, vmID string, networks []model.Network) error {
	if len(networks) == 0 {
		return c.updateNIC(ctx, vmID, 1, NetworkNAT, "")
	}
	for i, n := range networks {
		netType := NetworkNAT
		if v := strings.TrimSpace(n.NetworkConfig["type"]); v != "" {
			netType = NetworkType(v)
		}
		vmnet := strings.TrimSpace(n.NetworkConfig["vmnet"])
		if err := c.updateNIC(ctx, vmID, i+1, netType, vmnet); err != nil {
			return fmt.Errorf("configuring network %d (desired ip %s): %w", i+1, n.IP, err)
		}
		slog.Info("configured network adapter", "id", vmID, "nic", i+1, "mode", netType, "vmnet", vmnet, "desiredIP", n.IP)
	}
	return nil
}

// vmxMACAlreadyRegenerated reports whether the .vmx already carries
// the static MAC written by regenerateVMMACAndUUID (addressType
// "static" with an address in VMware's 00:50:56 manual range).
// Template clones instead carry a generated address, so this
// distinguishes "already regenerated by a previous attempt" from
// "still the template's identity".
func vmxMACAlreadyRegenerated(vmxPath string) (bool, error) {
	raw, err := os.ReadFile(vmxPath)
	if err != nil {
		return false, fmt.Errorf("read vmx %s: %w", vmxPath, err)
	}
	isStatic, staticMAC := false, false
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch key {
		case "ethernet0.addresstype":
			isStatic = strings.EqualFold(value, "static")
		case "ethernet0.address":
			staticMAC = strings.HasPrefix(strings.ToLower(value), "00:50:56:")
		}
	}
	return isStatic && staticMAC, nil
}

func (c *VMwareWorkstationClient) DeleteVM(cfg model.DeleteVMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.operationTimeoutDuration())
	defer cancel()

	slog.Info("searching for existing VM", "cluster", cfg.ClusterName, "name", cfg.Name)
	existingID, err := c.findVMID(ctx, cfg.ClusterName, cfg.Name)
	if err != nil || existingID == "" {
		slog.Debug("VM not found, skipping deletion", "cluster", cfg.ClusterName, "name", cfg.Name)
		return nil
	}

	if err := c.destroyVM(ctx, existingID); err != nil {
		return fmt.Errorf("failed to delete VM %q (id: %s): %w", cfg.Name, existingID, err)
	}

	slog.Info("deleted existing VM", "cluster", cfg.ClusterName, "name", cfg.Name, "id", existingID)
	return nil
}
