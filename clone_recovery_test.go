package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// --- fake vmrest -------------------------------------------------------

type fakeVMRest struct {
	mu         sync.Mutex
	vms        map[string]string // id -> path
	ips        map[string]string // id -> guest IP reported by /ip
	params     map[string]VMParam
	paramPaths []string // request paths hitting the params endpoints
	power      string   // raw vmrest power_state ("" ≡ poweredOff)
	hwPuts     int
	nicPuts    int
	seq        int
	defaultDir string
	failList   bool
	// legacyConfigParamsOnly simulates vmrest 1.3-era routing where
	// PUT /vms/{id}/params does not exist (plain-text 404) and only
	// PUT /vms/{id}/configparams is registered.
	legacyConfigParamsOnly bool
}

func (f *fakeVMRest) paramValue(id, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.params[id+"/"+name]
	return p.Value, ok
}

func (f *fakeVMRest) configPutCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.paramPaths {
		if strings.HasSuffix(p, "/configparams") || strings.HasSuffix(p, "/params") {
			n++
		}
	}
	return n
}

func (f *fakeVMRest) addVM(id, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[id] = path
}

func (f *fakeVMRest) hasPath(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.vms {
		if p == path {
			return true
		}
	}
	return false
}

func vmNameOfPath(p string) string {
	dir := filepath.Dir(p)
	return filepath.Base(dir)
}

func (f *fakeVMRest) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/vms", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failList {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":500,"message":"inventory boom"}`))
			return
		}
		out := []VMInfo{}
		for id, p := range f.vms {
			out = append(out, VMInfo{ID: id, Path: p})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /api/vms", func(w http.ResponseWriter, r *http.Request) {
		var req CloneRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.vms {
			stem := strings.TrimSuffix(filepath.Base(p), ".vmx")
			if strings.EqualFold(stem, req.Name) || strings.EqualFold(vmNameOfPath(p), req.Name) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"code":409,"message":"The virtual machine already exists"}`))
				return
			}
		}
		f.seq++
		id := fmt.Sprintf("vm-%d", f.seq)
		dir := filepath.Join(f.defaultDir, req.Name)
		_ = os.MkdirAll(dir, 0o755)
		vmxPath := filepath.Join(dir, req.Name+".vmx")
		_ = os.WriteFile(vmxPath, []byte("config.version = \"8\"\nethernet0.present = \"TRUE\"\n"), 0o644)
		f.vms[id] = vmxPath
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(VMInfo{ID: id, Path: vmxPath})
	})
	mux.HandleFunc("POST /api/vms/registration", func(w http.ResponseWriter, r *http.Request) {
		var req RegisterVMRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.seq++
		f.vms[fmt.Sprintf("vm-%d", f.seq)] = req.Path
		w.WriteHeader(200)
	})
	mux.HandleFunc("DELETE /api/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.vms, r.PathValue("id"))
		w.WriteHeader(200)
	})
	mux.HandleFunc("PUT /api/vms/{id}/power", func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 64)
		n, _ := r.Body.Read(body)
		action := strings.ToLower(strings.TrimSpace(string(body[:n])))
		f.mu.Lock()
		switch action {
		case "on":
			f.power = "poweredOn"
		case "suspend":
			f.power = "suspended"
		default:
			f.power = "poweredOff"
		}
		f.mu.Unlock()
		w.WriteHeader(200)
	})
	mux.HandleFunc("GET /api/vms/{id}/power", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		state := f.power
		f.mu.Unlock()
		if state == "" {
			state = "poweredOff"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"power_state": state})
	})
	mux.HandleFunc("PUT /api/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hwPuts++
		f.mu.Unlock()
		w.WriteHeader(200)
	})
	mux.HandleFunc("PUT /api/vms/{id}/nic/{n}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.nicPuts++
		f.mu.Unlock()
		w.WriteHeader(200)
	})
	mux.HandleFunc("GET /api/vms/{id}/ip", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ip, ok := f.ips[r.PathValue("id")]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"code":404,"message":"ip not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ip": ip})
	})
	putParam := func(w http.ResponseWriter, r *http.Request) {
		var p VMParam
		_ = json.NewDecoder(r.Body).Decode(&p)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paramPaths = append(f.paramPaths, r.URL.Path)
		if f.params == nil {
			f.params = map[string]VMParam{}
		}
		f.params[r.PathValue("id")+"/"+p.Name] = p
		w.WriteHeader(200)
	}
	mux.HandleFunc("PUT /api/vms/{id}/configparams", putParam)
	if !f.legacyConfigParamsOnly {
		mux.HandleFunc("PUT /api/vms/{id}/params", putParam)
	}
	mux.HandleFunc("GET /api/vms/{id}/params/{param}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paramPaths = append(f.paramPaths, r.URL.Path)
		p, ok := f.params[r.PathValue("id")+"/"+r.PathValue("param")]
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"code":404,"message":"parameter not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	return mux
}

func newFakeClient(t *testing.T, f *fakeVMRest) *VMwareWorkstationClient {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c := &VMwareWorkstationClient{}
	err := c.Init(model.PluginConfig{Conn: map[string]string{
		"baseURL":  srv.URL,
		"username": "vmuser",
		"password": "vmpass",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const (
	testCluster = "test-cluster"
	testVMName  = "test-cluster-control-plane-01.k8s.local"
	testTempl   = "Ubuntu 64-bit (2)"
)

func writeVMX(t *testing.T, vmxPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(vmxPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vmxPath, []byte("config.version = \"8\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setupWindowsSharedRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("shared-VM path resolution differs on this OS")
	}
	tmp := t.TempDir()
	t.Setenv("ProgramData", tmp)
	return tmp
}

func addTemplate(f *fakeVMRest, tmp string) {
	f.addVM("tpl-1", filepath.Join(tmp, "templates", testTempl, testTempl+".vmx"))
}

// The reported bug: a stale temp clone registered in another
// profile's "Virtual Machines" folder (vmrest running as a service
// account), files deleted from the shared folder but the inventory
// entry remains → clone POST 409. CreateVM must clean the stale
// registration and proceed.
func TestCreateVMRemovesStaleTempCloneOutsideSharedFolder(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default")}
	addTemplate(f, tmp)

	staleDir := filepath.Join(tmp, "Users", "svc-acct", "Documents", "Virtual Machines", testVMName)
	writeVMX(t, filepath.Join(staleDir, testVMName+".vmx"))
	f.addVM("stale-1", filepath.Join(staleDir, testVMName+".vmx"))

	c := newFakeClient(t, f)
	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		CPU:      2,
		RAM:      2048,
	})
	if err != nil {
		t.Fatalf("CreateVM = %v, want nil (stale temp clone should be recovered)", err)
	}
	if _, statErr := os.Stat(staleDir); !os.IsNotExist(statErr) {
		t.Errorf("stale temp dir still exists (stat err = %v)", statErr)
	}
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	if _, statErr := os.Stat(sharedVMX); statErr != nil {
		t.Errorf("shared VMX not created: %v", statErr)
	}
	if !f.hasPath(sharedVMX) {
		t.Error("shared VM not registered in fake inventory")
	}
	if f.hasPath(filepath.Join(staleDir, testVMName+".vmx")) {
		t.Error("stale VM still registered in inventory")
	}
}

// force=false + VM already in the shared folder: clone POST 409s,
// recovery must resume the existing VM instead of failing.
func TestCloneWithRecoveryResumesExistingSharedVM(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default")}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX)
	f.addVM("shared-1", sharedVMX)

	cfg := model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
	}
	got, resumed, err := c.cloneWithRecovery(context.Background(), "tpl-1", cfg)
	if err != nil {
		t.Fatalf("cloneWithRecovery = %v, want resume", err)
	}
	if !resumed {
		t.Error("expected resumed=true for existing shared VM with force=false")
	}
	if got == nil || got.ID != "shared-1" || filepath.Clean(got.Path) != filepath.Clean(sharedVMX) {
		t.Errorf("resumed VM = %+v, want shared-1 at %s", got, sharedVMX)
	}
}

// force=true + existing shared VM: recovery destroys it and clones fresh.
func TestCloneWithRecoveryForceRecreatesSharedVM(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default")}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX)
	f.addVM("shared-1", sharedVMX)

	cfg := model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		Force:    true,
	}
	got, resumed, err := c.cloneWithRecovery(context.Background(), "tpl-1", cfg)
	if err != nil {
		t.Fatalf("cloneWithRecovery force = %v, want recreated VM", err)
	}
	if resumed {
		t.Error("force=true must recreate, not resume")
	}
	if got == nil || got.ID == "shared-1" || got.ID == "" {
		t.Errorf("recreated VM = %+v, want a fresh id", got)
	}
	if f.hasPath(sharedVMX) && got != nil {
		// hasPath true is fine only if it is the NEW registration;
		// the old id must be gone either way.
		f.mu.Lock()
		_, oldStillThere := f.vms["shared-1"]
		f.mu.Unlock()
		if oldStillThere {
			t.Error("old shared VM still registered after force recreate")
		}
	}
	if _, statErr := os.Stat(sharedVMX); statErr != nil {
		t.Errorf("recreated shared VMX missing: %v", statErr)
	}
}

// Orphaned shared-folder files with NO vmrest registration (a
// previous destroy unregistered the VM but its file cleanup failed,
// or a move died midway) block the clone's shared-path guard. Even
// with force=false there is no VM to resume — recovery must clear
// the orphan directory and clone fresh instead of failing with
// "shared VM path already exists". This is the reported failure for
// test-cluster-worker-01 after a partial previous attempt.
func TestCreateVMRemovesOrphanedSharedFolderFiles(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default")}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX) // files on disk, deliberately NOT registered
	orphanContent, _ := os.ReadFile(sharedVMX)
	if len(orphanContent) == 0 {
		t.Fatal("failed to seed orphan VMX")
	}

	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		CPU:      2,
		RAM:      2048,
	})
	if err != nil {
		t.Fatalf("CreateVM = %v, want nil (orphaned shared files should be cleared and cloned fresh)", err)
	}
	if !f.hasPath(sharedVMX) {
		t.Error("shared VM not registered in fake inventory after recovery")
	}
	content, readErr := os.ReadFile(sharedVMX)
	if readErr != nil {
		t.Fatalf("reading recovered VMX: %v", readErr)
	}
	if string(content) == string(orphanContent) {
		t.Error("shared VMX is still the orphan file; expected a fresh clone")
	}
	// Fake clone writes ethernet0 into the temp clone's VMX; the
	// moved-to-shared file must carry it (proves fresh clone, and
	// MAC/UUID regeneration ran on it without error).
	if !strings.Contains(string(content), "ethernet0.present") {
		t.Errorf("recovered VMX missing fresh-clone content:\n%s", content)
	}
}

// A failed inventory lookup must surface as an error, not be treated
// as "slot is free" (which then dies with an opaque clone 409).
func TestEnsureCleanSlotSurfacesLookupFailure(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, failList: true}
	c := newFakeClient(t, f)
	args := model.VMArgs{ClusterName: testCluster, Name: testVMName}
	if err := c.ensureCleanSlot(context.Background(), args, true); err == nil {
		t.Fatal("ensureCleanSlot with failing inventory must return error, got nil")
	}
	// Empty inventory => clean slot, no error.
	f2 := &fakeVMRest{vms: map[string]string{}}
	c2 := newFakeClient(t, f2)
	if err := c2.ensureCleanSlot(context.Background(), args, true); err != nil {
		t.Errorf("ensureCleanSlot empty inventory = %v, want nil", err)
	}
	_ = tmp
}

// Regression: disk attach used endpoints "/api/vms/{id}/params" while
// baseURL already ends in /api, so requests went to /api/api/vms/...
// and vmrest answered 404 ("setting VM param scsi0.present: vmware
// api error (404): 404 page not found"). The vmrest write endpoint
// is PUT /vms/{id}/params on current versions with a
// /configparams fallback for older ones (read:
// GET /vms/{id}/params/{name}); both must be single-/api-prefixed.
func TestSetVMParamsUsesSingleAPIPrefix(t *testing.T) {
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: t.TempDir(), params: map[string]VMParam{}}
	c := newFakeClient(t, f)
	ctx := context.Background()

	params := []VMParam{
		{Name: "scsi0.present", Value: "TRUE"},
		{Name: "scsi0:1.fileName", Value: "data-disk-1.vmdk"},
		{Name: "scsi0:1.present", Value: "TRUE"},
	}
	if err := c.setVMParams(ctx, "vm-1", params); err != nil {
		t.Fatalf("setVMParams = %v, want nil", err)
	}

	// Slot 1 is now occupied; the finder must move to slot 2, and a
	// missing param (404) must read as a free slot without error.
	slot, err := c.findFreeSCSISlot(ctx, "vm-1")
	if err != nil {
		t.Fatalf("findFreeSCSISlot = %v", err)
	}
	if slot != "scsi0:2" {
		t.Errorf("free slot = %q, want scsi0:2", slot)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paramPaths {
		if strings.Contains(p, "/api/api/") {
			t.Errorf("request path has doubled /api prefix: %s", p)
		}
	}
	foundPUT := false
	for _, p := range f.paramPaths {
		if p == "/api/vms/vm-1/params" {
			foundPUT = true
		}
	}
	if !foundPUT {
		t.Errorf("no PUT to /api/vms/vm-1/params recorded; paths=%v", f.paramPaths)
	}
}

// Disk attach is idempotent: a partially attached disk (slot +
// fileName/present already set, file present) is completed by
// writing only the missing params, and a second run writes nothing.
func TestAttachConfiguredDisksIdempotent(t *testing.T) {
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: t.TempDir(), params: map[string]VMParam{}}
	c := newFakeClient(t, f)
	ctx := context.Background()

	vmDir := t.TempDir()
	vmxPath := filepath.Join(vmDir, "vm.vmx")
	if err := os.WriteFile(vmxPath, []byte("config.version = \"8\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diskPath := filepath.Join(vmDir, "data-disk-1.vmdk")
	if err := os.WriteFile(diskPath, []byte("sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	disks := []model.Disk{{SizeGB: 10}}

	// Partial prior attempt: slot chosen and two params set.
	if err := c.setVMParams(ctx, "vm-1", []VMParam{
		{Name: "scsi0:1.fileName", Value: "data-disk-1.vmdk"},
		{Name: "scsi0:1.present", Value: "TRUE"},
	}); err != nil {
		t.Fatal(err)
	}
	putsBefore := f.configPutCount()

	if err := c.AttachConfiguredDisks(ctx, "vm-1", vmxPath, disks, "lsilogic"); err != nil {
		t.Fatalf("AttachConfiguredDisks (partial) = %v", err)
	}
	if slot, found, _ := c.findDiskSlotByFileName(ctx, "vm-1", "data-disk-1.vmdk"); !found || slot != "scsi0:1" {
		t.Errorf("attached slot = %q (found=%v), want existing scsi0:1", slot, found)
	}
	for name, want := range map[string]string{
		"scsi0.present":      "TRUE",
		"scsi0.virtualDev":   "lsilogic",
		"scsi0:1.fileName":   "data-disk-1.vmdk",
		"scsi0:1.deviceType": "scsi-hardDisk",
		"scsi0:1.present":    "TRUE",
	} {
		if got, ok := f.paramValue("vm-1", name); !ok || got != want {
			t.Errorf("param %s = %q (ok=%v), want %q", name, got, ok, want)
		}
	}
	if content, _ := os.ReadFile(diskPath); string(content) != "sentinel" {
		t.Errorf("pre-existing disk file was recreated/modified: %q", content)
	}
	putsAfterFirst := f.configPutCount()
	if putsAfterFirst != putsBefore+3 {
		t.Errorf("first reconcile wrote %d configparams PUTs, want 3 (only the missing params)", putsAfterFirst-putsBefore)
	}

	// Second run: everything present — same slot, zero writes.
	if err := c.AttachConfiguredDisks(ctx, "vm-1", vmxPath, disks, "lsilogic"); err != nil {
		t.Fatalf("AttachConfiguredDisks (second run) = %v", err)
	}
	if slot, found, _ := c.findDiskSlotByFileName(ctx, "vm-1", "data-disk-1.vmdk"); !found || slot != "scsi0:1" {
		t.Errorf("second run slot = %q (found=%v), want scsi0:1", slot, found)
	}
	if got := f.configPutCount(); got != putsAfterFirst {
		t.Errorf("second run wrote %d extra configparams PUTs, want 0", got-putsAfterFirst)
	}
}

// Rerun after a partial attempt: a powered-off existing VM gets its
// missing disk params completed and is powered on; an already
// regenerated MAC is kept.
func TestCreateVMResumeReconcilesPoweredOffVM(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default"), params: map[string]VMParam{}}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX)
	// Simulate MAC regeneration already done by the failed attempt.
	vmxContent, err := os.ReadFile(sharedVMX)
	if err != nil {
		t.Fatal(err)
	}
	vmxContent = append(vmxContent, []byte("ethernet0.addressType = \"static\"\nethernet0.address = \"00:50:56:aa:bb:cc\"\n")...)
	if err := os.WriteFile(sharedVMX, vmxContent, 0o644); err != nil {
		t.Fatal(err)
	}
	f.addVM("shared-1", sharedVMX)

	// Partial disk state from the failed attempt: file + slot params
	// for fileName/present only.
	diskPath := filepath.Join(filepath.Dir(sharedVMX), "data-disk-1.vmdk")
	if err := os.WriteFile(diskPath, []byte("sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.setVMParams(context.Background(), "shared-1", []VMParam{
		{Name: "scsi0:1.fileName", Value: "data-disk-1.vmdk"},
		{Name: "scsi0:1.present", Value: "TRUE"},
	}); err != nil {
		t.Fatal(err)
	}

	err = c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		CPU:      2,
		RAM:      2048,
		Disks:    []model.Disk{{SizeGB: 10}},
	})
	if err != nil {
		t.Fatalf("CreateVM resume = %v, want nil (reconcile powered-off VM)", err)
	}
	for name, want := range map[string]string{
		"scsi0.present":      "TRUE",
		"scsi0.virtualDev":   "lsilogic",
		"scsi0:1.deviceType": "scsi-hardDisk",
	} {
		if got, ok := f.paramValue("shared-1", name); !ok || got != want {
			t.Errorf("param %s = %q (ok=%v), want %q", name, got, ok, want)
		}
	}
	if content, _ := os.ReadFile(diskPath); string(content) != "sentinel" {
		t.Errorf("disk file was recreated on resume: %q", content)
	}
	if after, _ := os.ReadFile(sharedVMX); !strings.Contains(string(after), "00:50:56:aa:bb:cc") {
		t.Errorf("already-regenerated MAC was churned:\n%s", after)
	}
	f.mu.Lock()
	power, hw, nic := f.power, f.hwPuts, f.nicPuts
	f.mu.Unlock()
	if power != "poweredOn" {
		t.Errorf("final power = %q, want poweredOn", power)
	}
	if hw == 0 || nic == 0 {
		t.Errorf("reconcile should re-apply hardware/NIC (hwPuts=%d nicPuts=%d)", hw, nic)
	}
}

// Rerun against a RUNNING existing VM whose configured disks are
// already attached: no reconfiguration at all — the historical
// adopt-and-power-on behavior is preserved.
func TestCreateVMResumeRunningSkipsReconfiguration(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default"), params: map[string]VMParam{}, power: "poweredOn"}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX)
	f.addVM("shared-1", sharedVMX)

	// Disk already attached by the original create.
	diskPath := filepath.Join(filepath.Dir(sharedVMX), "data-disk-1.vmdk")
	if err := os.WriteFile(diskPath, []byte("sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.setVMParams(context.Background(), "shared-1", []VMParam{
		{Name: "scsi0:1.fileName", Value: "data-disk-1.vmdk"},
		{Name: "scsi0:1.present", Value: "TRUE"},
	}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.paramPaths = nil
	f.mu.Unlock()

	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		CPU:      2,
		RAM:      2048,
		Disks:    []model.Disk{{SizeGB: 10}},
	})
	if err != nil {
		t.Fatalf("CreateVM resume running = %v, want nil", err)
	}
	if content, _ := os.ReadFile(diskPath); string(content) != "sentinel" {
		t.Errorf("attached disk file was churned on resume: %q", content)
	}
	f.mu.Lock()
	hw, nic := f.hwPuts, f.nicPuts
	f.mu.Unlock()
	if hw != 0 || nic != 0 {
		t.Errorf("running VM reconfigured: hwPuts=%d nicPuts=%d, want 0/0", hw, nic)
	}
}

// Rerun against a RUNNING existing VM that is MISSING its configured
// disks (e.g. disks added to the pool config after first creation):
// the VM must be power-cycled, disks attached, and powered back on —
// otherwise guest-side disk preparation fails with no device to pick.
func TestCreateVMResumeRunningAttachesMissingDisks(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: filepath.Join(tmp, "vmrest-default"), params: map[string]VMParam{}, power: "poweredOn"}
	addTemplate(f, tmp)

	c := newFakeClient(t, f)
	sharedVMX := c.resolveSharedVMXPath(testCluster, testVMName)
	writeVMX(t, sharedVMX)
	f.addVM("shared-1", sharedVMX)

	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: testCluster, Name: testVMName},
		Template: testTempl,
		CPU:      2,
		RAM:      2048,
		Disks:    []model.Disk{{SizeGB: 20}},
	})
	if err != nil {
		t.Fatalf("CreateVM resume running missing disks = %v, want nil", err)
	}
	if got, ok := f.paramValue("shared-1", "scsi0:1.fileName"); !ok || got != "data-disk-1.vmdk" {
		t.Errorf("disk was not attached on power-cycle resume: scsi0:1.fileName = %q (ok=%v)", got, ok)
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(sharedVMX), "data-disk-1.vmdk")); statErr != nil {
		t.Errorf("disk file was not created on power-cycle resume: %v", statErr)
	}
	f.mu.Lock()
	power, hw := f.power, f.hwPuts
	f.mu.Unlock()
	if power != "poweredOn" {
		t.Errorf("final power = %q, want poweredOn", power)
	}
	if hw == 0 {
		t.Error("powered-off reconciliation did not run after power cycle (hwPuts=0)")
	}
}

// Older vmrest (1.3-era Swagger) exposes only PUT
// /vms/{id}/configparams; PUT /vms/{id}/params answers plain-text
// 404. setVMParams must detect that and fall back.
func TestSetVMParamsFallsBackToConfigParams(t *testing.T) {
	f := &fakeVMRest{vms: map[string]string{}, defaultDir: t.TempDir(), params: map[string]VMParam{}, legacyConfigParamsOnly: true}
	c := newFakeClient(t, f)

	if err := c.setVMParams(context.Background(), "vm-1", []VMParam{{Name: "scsi0.present", Value: "TRUE"}}); err != nil {
		t.Fatalf("setVMParams fallback = %v, want nil", err)
	}
	if got, ok := f.paramValue("vm-1", "scsi0.present"); !ok || got != "TRUE" {
		t.Errorf("param after fallback = %q (ok=%v), want TRUE", got, ok)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paramPaths {
		if strings.Contains(p, "/api/api/") {
			t.Errorf("request path has doubled /api prefix: %s", p)
		}
	}
}

// Clones inheriting the template's persisted DHCP lease state all
// request the same IP; NIC bounces cannot move it (the guest
// re-requests the remembered address). getVMIP must stop waiting
// after its bounce attempts and return the duplicate IP so the host
// can deconflict it over SSH (machine-id reset + lease cleanup),
// instead of burning the whole lookup timeout and failing.
func TestGetVMIPReturnsDuplicateIPForHostDeconfliction(t *testing.T) {
	tmp := setupWindowsSharedRoot(t)
	worker1 := "test-cluster-worker-01.k8s.local"
	worker2 := "test-cluster-worker-02.k8s.local"
	f := &fakeVMRest{
		vms: map[string]string{
			"vm-1": filepath.Join(tmp, "Shared VMs", testCluster, worker1, worker1+".vmx"),
			"vm-2": filepath.Join(tmp, "Shared VMs", testCluster, worker2, worker2+".vmx"),
		},
		ips: map[string]string{"vm-1": "192.168.37.157", "vm-2": "192.168.37.157"},
	}
	c := newFakeClient(t, f)
	c.ipPollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ip, err := c.getVMIP(ctx, testCluster, worker2)
	if err != nil {
		t.Fatalf("getVMIP duplicate = %v, want duplicate IP returned for host deconfliction", err)
	}
	if ip != "192.168.37.157" {
		t.Errorf("getVMIP duplicate ip = %q, want 192.168.37.157", ip)
	}
	f.mu.Lock()
	nicsAfterDup := f.nicPuts
	f.mu.Unlock()
	if nicsAfterDup < 4 {
		t.Errorf("expected NIC bounce PUTs before giving up, nicPuts=%d", nicsAfterDup)
	}

	// A unique IP returns immediately with no further bounces.
	f.mu.Lock()
	f.ips["vm-2"] = "192.168.37.158"
	f.mu.Unlock()
	ip, err = c.getVMIP(ctx, testCluster, worker2)
	if err != nil || ip != "192.168.37.158" {
		t.Fatalf("getVMIP unique = %q, %v; want 192.168.37.158", ip, err)
	}
	f.mu.Lock()
	nicsAfterUnique := f.nicPuts
	f.mu.Unlock()
	if nicsAfterUnique != nicsAfterDup {
		t.Errorf("unique IP triggered extra NIC bounces: %d -> %d", nicsAfterDup, nicsAfterUnique)
	}
}

func TestIsStaleTempClonePath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows path semantics")
	}
	join := filepath.Join
	sharedDir := join("C:", "ProgramData", "VMware", "Shared VMs", testCluster, testVMName)
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"other profile default folder",
			join("C:", "Users", "svc", "Documents", "Virtual Machines", testVMName, testVMName+".vmx"), true},
		{"shared dest itself",
			join(sharedDir, testVMName+".vmx"), false},
		{"another cluster's shared VM",
			join("C:", "ProgramData", "VMware", "Shared VMs", "other-cluster", testVMName, testVMName+".vmx"), false},
		{"different name in Virtual Machines",
			join("C:", "Users", "me", "Documents", "Virtual Machines", "ubuntu-template", "ubuntu-template.vmx"), false},
		{"random folder root",
			join("D:", "vms", testVMName, testVMName+".vmx"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStaleTempClonePath(filepath.Clean(tc.path), testVMName, sharedDir); got != tc.want {
				t.Errorf("isStaleTempClonePath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestVMPathMatchesNameCaseInsensitive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows path semantics")
	}
	seg := string(filepath.Separator) + "test-cluster" + string(filepath.Separator)
	p := filepath.Join("C:", "ProgramData", "VMware", "Shared VMs", "TEST-CLUSTER", testVMName, testVMName+".vmx")
	if !vmPathMatchesName(filepath.Clean(p), seg, testVMName) {
		t.Error("cluster segment matching must be case-insensitive")
	}
}
