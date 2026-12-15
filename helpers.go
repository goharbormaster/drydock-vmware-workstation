package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

func (c *VMwareWorkstationClient) ensureCleanSlot(ctx context.Context, target model.VMArgs, force bool) error {
	slog.Info("searching for existing VM", "cluster", target.ClusterName, "name", target.Name)
	existingID, err := c.findVMID(ctx, target.ClusterName, target.Name)
	if err != nil {
		if errors.Is(err, errVMNotFound) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A failed inventory lookup must not be treated as "slot is
		// free": the clone would then die with an opaque 409.
		return fmt.Errorf("looking up existing VM %q in cluster %q: %w", target.Name, target.ClusterName, err)
	}
	if existingID == "" {
		return nil
	}

	if !force {
		return fmt.Errorf("VM %q already exists in cluster %q (id: %s)", target.Name, target.ClusterName, existingID)
	}

	slog.Warn("VM already exists, recreating due to force flag", "cluster", target.ClusterName, "name", target.Name, "id", existingID)
	if err := c.destroyVM(ctx, existingID); err != nil {
		return fmt.Errorf("failed to remove existing VM %q (id: %s): %w", target.Name, existingID, err)
	}

	slog.Info("deleted existing VM", "cluster", target.ClusterName, "name", target.Name, "id", existingID)
	return nil
}

// isAlreadyExistsErr recognizes vmrest clone conflicts (HTTP 409
// "The virtual machine already exists" and our own shared-path guard).
func isAlreadyExistsErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "already exists") || strings.Contains(lower, "(409)")
}

// cloneWithRecovery clones the VM, recovering from "already exists"
// conflicts (a VM with this name is still registered in vmrest —
// leftovers from a previous partial attempt survive file deletion
// because vmrest keeps its own inventory). It returns resumed=true
// when an existing shared-folder VM was adopted instead of cloned;
// the caller must then reconcile it idempotently (see
// resumeExistingVM), exactly like the force=false pre-check in
// CreateVM.
func (c *VMwareWorkstationClient) cloneWithRecovery(ctx context.Context, parentID string, cfg model.CreateVMArgs) (*VMInfo, bool, error) {
	slog.Info("cloning new VM into shared folder", "cluster", cfg.ClusterName, "name", cfg.Name, "template_id", parentID)
	newVM, err := c.cloneVM(ctx, parentID, cfg.Name, cfg.ClusterName)
	if err == nil {
		return newVM, false, nil
	}
	if !isAlreadyExistsErr(err) {
		return nil, false, fmt.Errorf("failed to clone VM into shared folder %q: %w", cfg.ClusterName, err)
	}

	sharedVMX := c.resolveSharedVMXPath(cfg.ClusterName, cfg.Name)
	sharedDir := filepath.Dir(sharedVMX)

	// Who owns the conflicting name in vmrest's inventory now?
	existingID, ferr := c.findVMID(ctx, "", cfg.Name)
	switch {
	case ferr == nil && existingID != "":
		if existingPath, perr := c.getVMPath(ctx, existingID); perr == nil {
			cleanPath := filepath.Clean(existingPath)
			inShared := filepath.Clean(filepath.Dir(cleanPath)) == filepath.Clean(sharedDir)
			switch {
			case inShared && !cfg.Force:
				slog.Info("VM already exists in shared folder, resuming it",
					"cluster", cfg.ClusterName, "name", cfg.Name, "id", existingID, "path", existingPath)
				return &VMInfo{ID: existingID, Path: cleanPath}, true, nil
			case inShared && cfg.Force:
				slog.Warn("VM already exists in shared folder, recreating due to force flag",
					"cluster", cfg.ClusterName, "name", cfg.Name, "id", existingID)
				if derr := c.destroyVM(ctx, existingID); derr != nil {
					return nil, false, fmt.Errorf("failed to remove existing VM %q (id: %s): %w", cfg.Name, existingID, derr)
				}
			default:
				// Stale temp clone registered outside the shared folder
				// (e.g. in a vmrest-service-account profile): remove the
				// registration and its files, then retry the clone.
				slog.Warn("removing stale VM registered outside shared folder",
					"cluster", cfg.ClusterName, "name", cfg.Name, "id", existingID, "path", existingPath)
				if derr := c.destroyVM(ctx, existingID); derr != nil {
					return nil, false, fmt.Errorf("failed to remove stale VM %q (id: %s): %w", cfg.Name, existingID, derr)
				}
			}
		}
		// Registered but its path could not be resolved: fall through
		// to the retry, which surfaces the conflict if it persists.
	case ferr == nil || errors.Is(ferr, errVMNotFound):
		// Not registered anywhere in vmrest inventory: any files in
		// the shared folder are orphans from a partial previous
		// attempt (unregistered by a destroy whose file cleanup
		// failed or raced a lock, or a move that died midway). There
		// is no VM to resume, and the clone's shared-path guard
		// keeps failing on the leftover directory — clear it
		// regardless of Force and retry the clone fresh. (This used
		// to happen only under Force, surfacing as the misleading
		// "still registered in vmrest inventory" error.)
		if _, statErr := os.Stat(sharedDir); statErr == nil {
			slog.Warn("removing orphaned VM files from shared folder (not in vmrest inventory)",
				"cluster", cfg.ClusterName, "name", cfg.Name, "path", sharedDir)
			removeDirWithRetry(ctx, sharedDir)
		}
	case cfg.Force:
		// Inventory lookup itself failed (not merely "not found"):
		// don't guess without Force; with Force, try the
		// register-and-destroy cleanup as before.
		slog.Warn("VM files may exist on disk in shared folder, cleaning up before retry", "cluster", cfg.ClusterName, "name", cfg.Name)
		c.cleanupOrphanedFiles(ctx, cfg.VMArgs)
	}

	newVM, err = c.cloneVM(ctx, parentID, cfg.Name, cfg.ClusterName)
	if err != nil {
		if isAlreadyExistsErr(err) {
			return nil, false, fmt.Errorf("failed to clone VM into shared folder %q: %w — a VM named %q is still registered in vmrest inventory or its files remain in the shared folder; delete the leftovers in VMware Workstation or enable Force recreation and retry", cfg.ClusterName, err, cfg.Name)
		}
		return nil, false, fmt.Errorf("failed to clone VM into shared folder %q: %w", cfg.ClusterName, err)
	}
	return newVM, false, nil
}

// removeDirWithRetry removes a VM directory, retrying briefly on
// transient locks (mirrors destroyVM's file cleanup).
func removeDirWithRetry(ctx context.Context, dir string) {
	for attempt := 0; attempt < 5; attempt++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (c *VMwareWorkstationClient) cleanupOrphanedFiles(ctx context.Context, target model.VMArgs) {
	sharedVMX := c.resolveSharedVMXPath(target.ClusterName, target.Name)
	if sharedVMX == "" {
		return
	}

	if err := c.registerVM(ctx, target.ClusterName, target.Name, sharedVMX); err == nil {
		if orphanID, findErr := c.findVMID(ctx, target.ClusterName, target.Name); findErr == nil && orphanID != "" {
			_ = c.destroyVM(ctx, orphanID)
			return
		}
	}

	vmDir := filepath.Dir(sharedVMX)
	if vmDir != "." && vmDir != string(filepath.Separator) {
		_ = os.RemoveAll(vmDir)
	}
}

func (c *VMwareWorkstationClient) destroyVM(ctx context.Context, vmID string) error {
	// Capture the .vmx path BEFORE unregistering/deleting from vmrest inventory
	vmxPath, _ := c.getVMPath(ctx, vmID)

	if err := c.setPowerState(ctx, vmID, PowerOff); err != nil {
		slog.Debug("power off before delete returned non-fatal error", "id", vmID, "error", err)
	}

	var lastErr error
	deletedFromInventory := false
	for attempt := 0; attempt < 5; attempt++ {
		err := c.deleteVM(ctx, vmID)
		if err == nil {
			deletedFromInventory = true
			break
		}

		lastErr = err
		errLower := strings.ToLower(err.Error())
		if !strings.Contains(errLower, "locked") && !strings.Contains(errLower, "in use") {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}

	if !deletedFromInventory {
		return lastErr
	}

	// vmrest DELETE on Shared VMs only unregisters the VM without removing files on disk.
	// Explicitly clean up the VM directory (and empty parent cluster directory).
	if vmxPath != "" {
		vmDir := filepath.Dir(filepath.Clean(vmxPath))
		if vmDir != "." && vmDir != string(filepath.Separator) {
			for attempt := 0; attempt < 5; attempt++ {
				if err := os.RemoveAll(vmDir); err == nil {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}

			// Remove parent cluster folder if it is now empty
			clusterDir := filepath.Dir(vmDir)
			if entries, err := os.ReadDir(clusterDir); err == nil && len(entries) == 0 {
				_ = os.Remove(clusterDir)
			}
		}
	}

	return nil
}

func createVMDKFile(ctx context.Context, binPath, diskPath string, sizeGB int, controllerType string) error {
	if binPath == "" {
		binPath = detectVDiskManager()
	}
	if binPath == "" {
		return fmt.Errorf("vmware-vdiskmanager executable not found")
	}

	// vmware-vdiskmanager -a only accepts: ide, buslogic, lsilogic
	adapter := "lsilogic"
	switch strings.ToLower(strings.TrimSpace(controllerType)) {
	case "ide":
		adapter = "ide"
	case "buslogic":
		adapter = "buslogic"
	}

	// -c: create, -s <size>GB: capacity, -a <adapter>: adapter type, -t 0: single growable VMDK
	cmd := exec.CommandContext(
		ctx,
		binPath,
		"-c",
		"-s", strconv.Itoa(sizeGB)+"GB",
		"-a", adapter,
		"-t", "0",
		diskPath,
	)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("vmware-vdiskmanager failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func detectVDiskManager() string {
	if runtime.GOOS == "windows" {
		defaultWin := `C:\Program Files (x86)\VMware\VMware Workstation\vmware-vdiskmanager.exe`
		if _, err := os.Stat(defaultWin); err == nil {
			return defaultWin
		}
		return "vmware-vdiskmanager.exe"
	}
	return "vmware-vdiskmanager"
}

func resolveDiskFileName(disk model.Disk, index int) string {
	var raw string
	if disk.DiskConfig != nil {
		raw = strings.TrimSpace(disk.DiskConfig["name"])
		if raw == "" {
			raw = strings.TrimSpace(disk.DiskConfig["fileName"])
		}
	}
	if raw != "" {
		raw = filepath.Base(raw)
	}
	if raw == "" || raw == "." || raw == string(filepath.Separator) {
		raw = fmt.Sprintf("data-disk-%d.vmdk", index+1)
	}
	if !strings.HasSuffix(strings.ToLower(raw), ".vmdk") {
		raw += ".vmdk"
	}
	return raw
}

func resolveDiskControllerType(disk model.Disk, fallback string) string {
	if disk.DiskConfig != nil {
		if v := strings.TrimSpace(disk.DiskConfig["controllerType"]); v != "" {
			return v
		}
		if v := strings.TrimSpace(disk.DiskConfig["adapter"]); v != "" {
			return v
		}
	}
	if fallback != "" {
		return fallback
	}
	return "lsilogic"
}

func cleanupVMDKFiles(diskPath string) {
	base := strings.TrimSuffix(diskPath, filepath.Ext(diskPath))
	if matches, err := filepath.Glob(base + "*.vmdk"); err == nil && len(matches) > 0 {
		for _, m := range matches {
			_ = os.Remove(m)
		}
		return
	}
	_ = os.Remove(diskPath)
}
