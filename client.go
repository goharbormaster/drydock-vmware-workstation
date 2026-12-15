package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// errVMNotFound marks "no such VM in the vmrest inventory" lookup
// results, so callers can tell a genuine miss from an API failure
// (previously both were indistinguishable fmt errors, and a failed
// list was silently treated as "no existing VM" → clone-time 409).
var errVMNotFound = errors.New("vm not found")

func (c *VMwareWorkstationClient) Init(config model.PluginConfig) error {
	rawURL := strings.TrimSpace(config.Conn["baseURL"])
	if rawURL == "" {
		return fmt.Errorf("missing or invalid 'baseURL' in connection config")
	}

	parsedURL, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return fmt.Errorf("invalid 'baseURL' %q: must be a valid http or https URL", rawURL)
	}

	username := strings.TrimSpace(config.Conn["username"])
	if username == "" {
		return fmt.Errorf("missing or invalid 'username' in connection config")
	}

	password := config.Conn["password"]
	if password == "" {
		return fmt.Errorf("missing or invalid 'password' in connection config")
	}

	c.baseURL = strings.TrimRight(rawURL, "/")
	if !strings.HasSuffix(c.baseURL, "/api") {
		c.baseURL += "/api"
	}
	c.username = username
	c.password = password
	c.operationTimeout = secondsSetting(config.Settings, "operationTimeoutSeconds", defaultOperationTimeout)
	c.ipLookupTimeout = secondsSetting(config.Settings, "ipLookupTimeoutSeconds", defaultIPLookupTimeout)
	c.ipPollInterval = secondsSetting(config.Settings, "ipPollIntervalSeconds", ipPollInterval)
	c.httpClient = &http.Client{Timeout: c.operationTimeout}
	c.additionalConfig = config.Additional

	return nil
}

// secondsSetting parses an integer-seconds plugin setting, falling back
// (with a warning) when unset, non-numeric, or non-positive.
func secondsSetting(settings map[string]string, key string, fallback time.Duration) time.Duration {
	raw, ok := settings[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	secs, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || secs <= 0 {
		slog.Warn("ignoring invalid plugin setting value, using default",
			"key", key, "value", raw, "default", fallback.String())
		return fallback
	}
	return time.Duration(secs) * time.Second
}

func (c *VMwareWorkstationClient) operationTimeoutDuration() time.Duration {
	if c.operationTimeout > 0 {
		return c.operationTimeout
	}
	return defaultOperationTimeout
}

func (c *VMwareWorkstationClient) ipLookupTimeoutDuration() time.Duration {
	if c.ipLookupTimeout > 0 {
		return c.ipLookupTimeout
	}
	return defaultIPLookupTimeout
}

func (c *VMwareWorkstationClient) ipPollIntervalDuration() time.Duration {
	if c.ipPollInterval > 0 {
		return c.ipPollInterval
	}
	return ipPollInterval
}

func (c *VMwareWorkstationClient) listVMs(ctx context.Context) ([]VMInfo, error) {
	var vms []VMInfo
	err := c.doJSON(ctx, http.MethodGet, "/vms", nil, &vms)
	return vms, err
}

// vmPathMatchesName reports whether a VM's .vmx path belongs to the VM
// named exactly name (directory base name or .vmx file stem), optionally
// restricted to a cluster folder segment. Exact matching matters: the old
// substring match could resolve "worker-01" to "worker-011" or a template
// lookup for "ubuntu" to "ubuntu-template" — and callers power off/delete
// the result.
func vmPathMatchesName(cleanPath, clusterSegment, name string) bool {
	if name == "" {
		return false
	}
	// Windows paths are case-insensitive; vmrest may normalize case
	// differently than the paths we constructed.
	if clusterSegment != "" && !strings.Contains(strings.ToLower(cleanPath), strings.ToLower(clusterSegment)) {
		return false
	}
	dirBase := filepath.Base(filepath.Dir(cleanPath))
	stem := strings.TrimSuffix(filepath.Base(cleanPath), ".vmx")
	return strings.EqualFold(dirBase, name) || strings.EqualFold(stem, name)
}

func (c *VMwareWorkstationClient) findVMID(ctx context.Context, clusterName, pathSubstring string) (string, error) {
	vms, err := c.listVMs(ctx)
	if err != nil {
		return "", err
	}
	slog.Debug("listed VMs from vmrest", "count", len(vms))

	clusterSegment := ""
	if clusterName != "" {
		clusterSegment = string(filepath.Separator) + clusterName + string(filepath.Separator)
	}

	for _, vm := range vms {
		cleanPath := filepath.Clean(vm.Path)
		if vmPathMatchesName(cleanPath, clusterSegment, pathSubstring) {
			return vm.ID, nil
		}
	}

	if clusterName != "" {
		return "", fmt.Errorf("%w: no VM matching %q in shared folder %q", errVMNotFound, pathSubstring, clusterName)
	}
	return "", fmt.Errorf("%w: no VM matching %q", errVMNotFound, pathSubstring)
}

// isStaleTempClonePath reports whether cleanPath looks like a leftover
// temporary clone of the VM named name: its directory is named after
// the VM, its parent is a "Virtual Machines" library folder (any
// user/profile/root — vmrest may run as a service account whose home
// differs from this process), and it is NOT the shared-folder target.
func isStaleTempClonePath(cleanPath, name, sharedDestDir string) bool {
	if name == "" {
		return false
	}
	dir := filepath.Dir(cleanPath)
	if filepath.Clean(dir) == filepath.Clean(sharedDestDir) {
		return false
	}
	dirBase := filepath.Base(dir)
	stem := strings.TrimSuffix(filepath.Base(cleanPath), ".vmx")
	if !strings.EqualFold(dirBase, name) && !strings.EqualFold(stem, name) {
		return false
	}
	return strings.EqualFold(filepath.Base(filepath.Dir(dir)), "Virtual Machines")
}

func (c *VMwareWorkstationClient) cloneVM(ctx context.Context, parentID, name, clusterName string) (*VMInfo, error) {
	if strings.TrimSpace(clusterName) != "" {
		// Remove a stale temp clone from a previous failed attempt.
		// Guarded by isStaleTempClonePath so a user's template or the
		// shared-folder VM itself is never touched here. (Previously
		// only the exact %USERPROFILE%\Documents\Virtual Machines
		// path was recognized; when vmrest runs as another account
		// the stale clone survived and the clone POST then failed
		// with 409 "The virtual machine already exists".)
		sharedDestDir := filepath.Dir(c.resolveSharedVMXPath(clusterName, name))
		if staleID, err := c.findVMID(ctx, "", name); err == nil && staleID != "" {
			if stalePath, pathErr := c.getVMPath(ctx, staleID); pathErr == nil && isStaleTempClonePath(filepath.Clean(stalePath), name, sharedDestDir) {
				slog.Warn("removing stale temporary VM from default directory", "name", name, "id", staleID, "path", stalePath)
				_ = c.setPowerState(ctx, staleID, PowerOff)
				_ = c.deleteVM(ctx, staleID)
				_ = os.RemoveAll(filepath.Dir(filepath.Clean(stalePath)))
			}
		}
	}

	req := CloneRequest{
		Name:     name,
		ParentID: parentID,
	}
	var tempVM VMInfo
	if err := c.doJSON(ctx, http.MethodPost, "/vms", req, &tempVM); err != nil {
		return nil, err
	}

	if strings.TrimSpace(clusterName) == "" {
		return &tempVM, nil
	}

	srcVMX, err := c.getVMPath(ctx, tempVM.ID)
	if err != nil {
		return nil, fmt.Errorf("resolving cloned VM path: %w", err)
	}

	destVMX := c.resolveSharedVMXPath(clusterName, name)
	destDir := filepath.Dir(destVMX)
	srcDir := filepath.Dir(srcVMX)

	if filepath.Clean(srcDir) != filepath.Clean(destDir) {
		if _, err := os.Stat(destDir); err == nil {
			_ = c.deleteVM(ctx, tempVM.ID)
			return nil, fmt.Errorf("shared VM path %q already exists", destDir)
		}

		if err := os.MkdirAll(filepath.Dir(destDir), 0755); err != nil {
			return nil, fmt.Errorf("creating shared cluster directory %q: %w", filepath.Dir(destDir), err)
		}

		if err := moveDir(srcDir, destDir); err != nil {
			return nil, fmt.Errorf("moving cloned VM to shared folder %q: %w", destDir, err)
		}

		_ = c.deleteVM(ctx, tempVM.ID)

		if err := c.registerVM(ctx, clusterName, name, destVMX); err != nil {
			errLower := strings.ToLower(err.Error())
			if !strings.Contains(errLower, "already added") && !strings.Contains(errLower, "already exists") {
				return nil, fmt.Errorf("registering relocated VM in shared folder %q: %w", clusterName, err)
			}
			slog.Warn("VM already present in inventory, skipping explicit registration", "cluster", clusterName, "name", name, "path", destVMX)
		}

		sharedID, err := c.findVMID(ctx, clusterName, name)
		if err != nil {
			return nil, fmt.Errorf("finding registered VM in shared folder %q: %w", clusterName, err)
		}

		return &VMInfo{
			ID:   sharedID,
			Path: destVMX,
		}, nil
	}

	return &tempVM, nil
}

func (c *VMwareWorkstationClient) updateHardware(ctx context.Context, vmID string, cpus, memoryMB int) error {
	req := ConfigRequest{
		Processors: cpus,
		Memory:     memoryMB,
	}
	return c.doJSON(ctx, http.MethodPut, "/vms/"+url.PathEscape(vmID), req, nil)
}

func (c *VMwareWorkstationClient) updateNIC(ctx context.Context, vmID string, nicIndex int, netType NetworkType, vmnet string) error {
	req := NICRequest{
		Type:  netType,
		Vmnet: vmnet,
	}
	endpoint := fmt.Sprintf("/vms/%s/nic/%d", url.PathEscape(vmID), nicIndex)
	return c.doJSON(ctx, http.MethodPut, endpoint, req, nil)
}

func (c *VMwareWorkstationClient) setPowerState(ctx context.Context, vmID string, state PowerState) error {
	_, err := c.doRaw(ctx, http.MethodPut, "/vms/"+url.PathEscape(vmID)+"/power", strings.NewReader(string(state)), mediaTypeVMwareJSON)
	return err
}

// getRawPowerState returns the vmrest-reported power state string,
// normalized to lower case (e.g. "poweredon", "poweredoff",
// "suspended"). Callers that must distinguish suspended from off
// (reconfiguration is only safe while fully powered off) use this
// instead of getPowerState.
func (c *VMwareWorkstationClient) getRawPowerState(ctx context.Context, vmID string) (string, error) {
	var resp VMPowerResponse
	if err := c.doJSON(ctx, http.MethodGet, "/vms/"+url.PathEscape(vmID)+"/power", nil, &resp); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(resp.PowerState)), nil
}

func (c *VMwareWorkstationClient) getPowerState(ctx context.Context, vmID string) (model.PowerState, error) {
	raw, err := c.getRawPowerState(ctx, vmID)
	if err != nil {
		return model.PowerStateUnknown, err
	}

	switch raw {
	case "poweredon":
		return model.PowerStateOn, nil
	case "poweredoff", "suspended":
		return model.PowerStateOff, nil
	default:
		return model.PowerStateUnknown, nil
	}
}

func (c *VMwareWorkstationClient) deleteVM(ctx context.Context, vmID string) error {
	_, err := c.doRaw(ctx, http.MethodDelete, "/vms/"+url.PathEscape(vmID), nil, "")
	return err
}

func (c *VMwareWorkstationClient) registerVM(ctx context.Context, _, name, vmxPath string) error {
	reqBody := RegisterVMRequest{
		Name: name,
		Path: vmxPath,
	}
	return c.doJSON(ctx, http.MethodPost, "/vms/registration", reqBody, nil)
}

func (c *VMwareWorkstationClient) unregisterVM(ctx context.Context, vmID string) error {
	return c.deleteVM(ctx, vmID)
}

func (c *VMwareWorkstationClient) getVMPath(ctx context.Context, id string) (string, error) {
	vms, err := c.listVMs(ctx)
	if err != nil {
		return "", err
	}
	for _, vm := range vms {
		if vm.ID == id {
			return vm.Path, nil
		}
	}
	return "", fmt.Errorf("VM with id %q not found", id)
}

func (c *VMwareWorkstationClient) ensureVMRunning(ctx context.Context, vmID, vmName string) error {
	state, err := c.getPowerState(ctx, vmID)
	if err != nil {
		slog.Warn("could not query VM power state, attempting power on", "vm", vmName, "id", vmID, "error", err)
		return c.setPowerState(ctx, vmID, PowerOn)
	}

	if state == model.PowerStateOn {
		slog.Info("VM is already running, skipping power on", "vm", vmName, "id", vmID)
		return nil
	}

	slog.Info("VM is not running, powering on", "vm", vmName, "id", vmID, "current_state", state)
	return c.setPowerState(ctx, vmID, PowerOn)
}

func (c *VMwareWorkstationClient) getVMIP(ctx context.Context, clusterName, vmName string) (string, error) {
	vmID, err := c.findVMID(ctx, clusterName, vmName)
	if err != nil {
		return "", fmt.Errorf("finding VM %q in cluster %q: %w", vmName, clusterName, err)
	}

	if err := c.ensureVMRunning(ctx, vmID, vmName); err != nil {
		return "", fmt.Errorf("ensuring VM %q is running: %w", vmName, err)
	}

	ticker := time.NewTicker(c.ipPollIntervalDuration())
	defer ticker.Stop()

	var lastErr error
	duplicateCycles := 0

	for {
		ip, err := c.fetchValidIPv4(ctx, vmID)
		if err == nil {
			if conflictVM, hasConflict := c.findIPConflict(ctx, vmID, ip); hasConflict {
				duplicateCycles++
				lastErr = fmt.Errorf("duplicate IP %s already used by %s", ip, conflictVM)
				slog.Warn("detected duplicate IP across VMs, waiting for DHCP renewal",
					"vm", vmName,
					"conflict_with", conflictVM,
					"ip", ip,
					"attempt", duplicateCycles,
				)

				// Bounce NIC to force guest DHCP client to request a new lease
				if duplicateCycles == 3 || duplicateCycles == 8 {
					_ = c.updateNIC(ctx, vmID, 1, NetworkHostOnly, "")
					select {
					case <-ctx.Done():
						return "", fmt.Errorf("timeout waiting for IP of VM %q (last error: %v): %w", vmName, lastErr, ctx.Err())
					case <-time.After(c.ipPollIntervalDuration()):
					}
					_ = c.updateNIC(ctx, vmID, 1, NetworkNAT, "")
				}

				// Clones of one template share its persisted DHCP
				// lease state, so every clone may REQUEST the same IP
				// (even with a fresh MAC) and NIC bounces cannot move
				// it — the guest client re-requests the remembered
				// address. After the bounces above, stop waiting and
				// return the duplicate: the host deconflicts it over
				// SSH (machine-id reset + lease-file cleanup + renew),
				// which is the only layer that can clear the guest's
				// remembered lease. Burning the full lookup timeout
				// here just stalls the deploy.
				if duplicateCycles >= 11 {
					slog.Warn("returning duplicate IP for host-side deconfliction",
						"vm", vmName,
						"ip", ip,
						"conflict_with", conflictVM,
					)
					return ip, nil
				}
			} else {
				return ip, nil
			}
		} else {
			lastErr = err
			slog.Debug("waiting for VM IPv4 address", "vm", vmName, "id", vmID, "reason", err)
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("timeout waiting for IP of VM %q (last error: %v): %w", vmName, lastErr, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (c *VMwareWorkstationClient) AttachConfiguredDisks(ctx context.Context, vmID, vmxPath string, disks []model.Disk, defaultControllerType string) error {
	if len(disks) == 0 {
		return nil
	}
	if vmID == "" {
		return fmt.Errorf("vmID is required")
	}

	if vmxPath == "" {
		var err error
		vmxPath, err = c.getVMPath(ctx, vmID)
		if err != nil {
			return fmt.Errorf("resolving VM path: %w", err)
		}
	}
	vmDir := filepath.Dir(vmxPath)

	// Resolved lazily per disk: an already-attached disk with its
	// file present needs no vdiskmanager at all (idempotent re-runs).
	vdiskManagerPath := detectVDiskManager()

	for i, disk := range disks {
		if disk.SizeGB <= 0 {
			return fmt.Errorf("invalid disk size %d GB for disk %d", disk.SizeGB, i)
		}
		diskName := resolveDiskFileName(disk, i)
		controllerType := resolveDiskControllerType(disk, defaultControllerType)

		if _, err := c.createAndAttachDiskInDir(ctx, vmID, vmDir, diskName, disk.SizeGB, controllerType, vdiskManagerPath); err != nil {
			return fmt.Errorf("attaching disk %d (%q): %w", i, diskName, err)
		}
	}

	return nil
}

// CreateAndAttachDisk creates a single VMDK file and attaches it to the next available SCSI slot.
func (c *VMwareWorkstationClient) CreateAndAttachDisk(
	ctx context.Context,
	vmID string,
	diskName string,
	sizeGB int,
	diskControllerType string,
	vdiskManagerPath string,
) (string, error) {
	if vmID == "" {
		return "", fmt.Errorf("vmID is required")
	}

	vmxPath, err := c.getVMPath(ctx, vmID)
	if err != nil {
		return "", fmt.Errorf("resolving VM path: %w", err)
	}
	vmDir := filepath.Dir(vmxPath)

	return c.createAndAttachDiskInDir(ctx, vmID, vmDir, diskName, sizeGB, diskControllerType, vdiskManagerPath)
}

// createAndAttachDiskInDir ensures diskName is attached to the VM at
// a SCSI slot with the controller params present — idempotently:
//
//   - already attached (some slot's .fileName matches): only missing
//     or differing params are written; a missing VMDK file is
//     recreated, an existing one is reused untouched;
//   - not attached: a leftover VMDK file from a failed attempt is
//     reused rather than erroring, a free slot is chosen, and the
//     full param set is ensured. On param-write failure only a file
//     created by this call is removed (a pre-existing file stays for
//     the next retry to reuse).
func (c *VMwareWorkstationClient) createAndAttachDiskInDir(
	ctx context.Context,
	vmID string,
	vmDir string,
	diskName string,
	sizeGB int,
	diskControllerType string,
	vdiskManagerPath string,
) (string, error) {
	if sizeGB <= 0 {
		return "", fmt.Errorf("sizeGB must be greater than 0")
	}
	if diskName == "" {
		diskName = "data-disk.vmdk"
	}
	if !strings.HasSuffix(strings.ToLower(diskName), ".vmdk") {
		diskName += ".vmdk"
	}
	if diskControllerType == "" {
		diskControllerType = "lsilogic"
	}

	diskPath := filepath.Join(vmDir, diskName)
	_, statErr := os.Stat(diskPath)
	fileExists := statErr == nil

	// 1. Already attached somewhere? Compare params and fill gaps.
	if slot, found, err := c.findDiskSlotByFileName(ctx, vmID, diskName); err != nil {
		return "", fmt.Errorf("finding existing attachment for disk %q: %w", diskName, err)
	} else if found {
		created := false
		if !fileExists {
			if err := createVMDKFile(ctx, vdiskManagerPath, diskPath, sizeGB, diskControllerType); err != nil {
				return "", err
			}
			created = true
		}
		if err := c.ensureVMParams(ctx, vmID, diskParams(slot, diskName, diskControllerType)); err != nil {
			if created {
				_ = os.Remove(diskPath)
			}
			return "", err
		}
		slog.Info("disk already attached, params present", "disk", diskName, "slot", slot)
		return slot, nil
	}

	// 2. Not attached: reuse a leftover file if present, else create.
	created := false
	if !fileExists {
		if err := createVMDKFile(ctx, vdiskManagerPath, diskPath, sizeGB, diskControllerType); err != nil {
			return "", err
		}
		created = true
	}

	// 3. Pick a free slot (scsi0:1 .. scsi0:15, skipping scsi0:7) and
	// ensure the full param set (compares first, writes only gaps).
	slot, err := c.findFreeSCSISlot(ctx, vmID)
	if err != nil {
		if created {
			cleanupVMDKFiles(diskPath)
		}
		return "", fmt.Errorf("finding free SCSI slot: %w", err)
	}
	if err := c.ensureVMParams(ctx, vmID, diskParams(slot, diskName, diskControllerType)); err != nil {
		if created {
			cleanupVMDKFiles(diskPath)
		}
		return "", err
	}

	return slot, nil
}

// diskParams is the full desired param set for a disk attached at slot.
func diskParams(slot, diskName, controllerType string) []VMParam {
	return []VMParam{
		{Name: "scsi0.present", Value: "TRUE"},
		{Name: "scsi0.virtualDev", Value: controllerType},
		{Name: slot + ".fileName", Value: diskName},
		{Name: slot + ".deviceType", Value: "scsi-hardDisk"},
		{Name: slot + ".present", Value: "TRUE"},
	}
}

// findDiskSlotByFileName returns the SCSI slot whose .fileName param
// points at diskName (compared by base name, case-insensitive).
func (c *VMwareWorkstationClient) findDiskSlotByFileName(ctx context.Context, vmID, diskName string) (string, bool, error) {
	for unit := 1; unit <= 15; unit++ {
		if unit == 7 {
			continue // SCSI ID 7 is reserved for the virtual controller itself
		}
		slot := fmt.Sprintf("scsi0:%d", unit)
		param, found, err := c.getVMParam(ctx, vmID, slot+".fileName")
		if err != nil {
			return "", false, err
		}
		if found && strings.EqualFold(filepath.Base(param.Value), filepath.Base(diskName)) {
			return slot, true, nil
		}
	}
	return "", false, nil
}

// getVMParam reads one VM param via GET /vms/{id}/params/{name}.
// A 404 (param absent) reports found=false with no error.
func (c *VMwareWorkstationClient) getVMParam(ctx context.Context, vmID, name string) (VMParam, bool, error) {
	endpoint := fmt.Sprintf("/vms/%s/params/%s", url.PathEscape(vmID), url.PathEscape(name))
	var param VMParam
	if err := c.doJSON(ctx, "GET", endpoint, nil, &param); err != nil {
		if isVMRest404(err) {
			return VMParam{}, false, nil
		}
		return VMParam{}, false, err
	}
	return param, true, nil
}

// isVMRest404 reports whether err is a vmrest HTTP 404 (doRaw formats
// errors as "vmware api error (<code>): ...").
func isVMRest404(err error) bool {
	return err != nil && strings.Contains(err.Error(), "(404)")
}

// vmParamValueMatches compares a current param value with the desired
// one. fileName params may be stored as a bare name or a path, so
// they compare by base name; everything else compares trimmed,
// case-insensitively ("TRUE" vs "true").
func vmParamValueMatches(name, current, desired string) bool {
	if strings.HasSuffix(strings.ToLower(name), ".filename") {
		return strings.EqualFold(filepath.Base(current), filepath.Base(desired))
	}
	return strings.EqualFold(strings.TrimSpace(current), strings.TrimSpace(desired))
}

// ensureVMParams makes every desired param present with the desired
// value, writing only params that are missing or differ.
func (c *VMwareWorkstationClient) ensureVMParams(ctx context.Context, vmID string, desired []VMParam) error {
	var missing []VMParam
	for _, p := range desired {
		cur, found, err := c.getVMParam(ctx, vmID, p.Name)
		if err != nil {
			return fmt.Errorf("getting VM param %s: %w", p.Name, err)
		}
		if !found || !vmParamValueMatches(p.Name, cur.Value, p.Value) {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	names := make([]string, len(missing))
	for i, p := range missing {
		names[i] = p.Name
	}
	slog.Info("setting missing/differing VM params", "id", vmID, "params", names)
	return c.setVMParams(ctx, vmID, missing)
}

// setVMParams sets VM .vmx params one by one. The write endpoint is
// PUT /vms/{id}/params on current vmrest versions (verified live:
// the route exists and answers JSON errors), while vmrest 1.3-era
// Swagger documents PUT /vms/{id}/configparams instead — that route
// 404s with a plain-text body on current versions, which is how the
// fallback is detected. Reads always use GET /vms/{id}/params/{name}.
// (baseURL already ends in /api — endpoints passed to doJSON must
// NOT repeat it; a doubled /api/api prefix 404s in vmrest.)
func (c *VMwareWorkstationClient) setVMParams(ctx context.Context, vmID string, params []VMParam) error {
	for _, p := range params {
		if err := c.putVMParam(ctx, vmID, "params", p); err != nil {
			if isPlainVMRest404(err) {
				if ferr := c.putVMParam(ctx, vmID, "configparams", p); ferr == nil {
					continue
				}
			}
			return fmt.Errorf("setting VM param %s: %w", p.Name, err)
		}
	}
	return nil
}

func (c *VMwareWorkstationClient) putVMParam(ctx context.Context, vmID, collection string, p VMParam) error {
	endpoint := fmt.Sprintf("/vms/%s/%s", url.PathEscape(vmID), collection)
	return c.doJSON(ctx, "PUT", endpoint, p, nil)
}

// isPlainVMRest404 reports whether err is vmrest's plain-text routing
// 404 ("404 page not found" body — Go mux answering an unmatched
// route), as opposed to a JSON API error from a matched route.
func isPlainVMRest404(err error) bool {
	return err != nil && strings.HasSuffix(strings.TrimSpace(err.Error()), "404 page not found")
}

func (c *VMwareWorkstationClient) findFreeSCSISlot(ctx context.Context, vmID string) (string, error) {
	for unit := 1; unit <= 15; unit++ {
		if unit == 7 {
			continue // SCSI ID 7 is reserved for the virtual controller itself
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}

		slot := fmt.Sprintf("scsi0:%d", unit)
		param, found, err := c.getVMParam(ctx, vmID, slot+".present")
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("checking slot %s: %w", slot, err)
		}
		// Absent param (404) or explicitly not present => free slot.
		if !found || !strings.EqualFold(param.Value, "TRUE") {
			return slot, nil
		}
	}
	return "", fmt.Errorf("no free SCSI slots available on scsi0")
}

func (c *VMwareWorkstationClient) findIPConflict(ctx context.Context, selfVMID, candidateIP string) (string, bool) {
	vms, err := c.listVMs(ctx)
	if err != nil {
		return "", false
	}

	for _, vm := range vms {
		if vm.ID == selfVMID {
			continue
		}
		state, err := c.getPowerState(ctx, vm.ID)
		if err != nil || state != model.PowerStateOn {
			continue
		}
		otherIP, err := c.fetchValidIPv4(ctx, vm.ID)
		if err == nil && otherIP == candidateIP {
			return filepath.Base(vm.Path), true
		}
	}
	return "", false
}

func (c *VMwareWorkstationClient) fetchValidIPv4(ctx context.Context, vmID string) (string, error) {
	var resp VMIPResponse
	if err := c.doJSON(ctx, http.MethodGet, "/vms/"+url.PathEscape(vmID)+"/ip", nil, &resp); err != nil {
		return "", err
	}

	rawIP := strings.TrimSpace(resp.IP)
	parsed := net.ParseIP(rawIP)
	if parsed == nil || parsed.To4() == nil || parsed.IsLoopback() {
		return "", fmt.Errorf("invalid or non-IPv4 address reported: %q", rawIP)
	}
	return rawIP, nil
}

func (c *VMwareWorkstationClient) doJSON(ctx context.Context, method, endpoint string, payload, dest any) error {
	var body io.Reader
	var contentType string
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshaling payload: %w", err)
		}
		body = bytes.NewBuffer(data)
		contentType = mediaTypeVMwareJSON
	}
	respBytes, err := c.doRaw(ctx, method, endpoint, body, contentType)
	if err != nil {
		return err
	}
	if dest != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dest); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}

func (c *VMwareWorkstationClient) doRaw(ctx context.Context, method, endpoint string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", mediaTypeVMwareJSON)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr VMErrorResponse
		if json.Unmarshal(respBytes, &apiErr) == nil && apiErr.Message != "" {
			return nil, fmt.Errorf("vmware api error (%d): %s", resp.StatusCode, apiErr.Message)
		}
		return nil, fmt.Errorf("vmware api error (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return respBytes, nil
}
