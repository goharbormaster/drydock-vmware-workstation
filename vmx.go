package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func (c *VMwareWorkstationClient) resolveSharedVMXPath(clusterName, vmName string) string {
	if runtime.GOOS == "windows" {
		programData := os.Getenv("ProgramData")
		if programData == "" {
			programData = `C:\ProgramData`
		}
		return filepath.Join(programData, "VMware", "VMware Workstation", "Shared VMs", clusterName, vmName, vmName+".vmx")
	}

	return filepath.Join("/var/lib/vmware/Shared VMs", clusterName, vmName, vmName+".vmx")
}

func moveDir(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)

		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}

		return copyFile(path, target, info.Mode())
	})
	if err != nil {
		return err
	}

	return os.RemoveAll(src)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}

	return out.Close()
}

// generateStaticVMwareMAC generates a unique unicast MAC address in VMware's static OUI range (00:50:56:xx:yy:zz).
func generateStaticVMwareMAC() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating random MAC bytes: %w", err)
	}
	// VMware static MAC range: 00:50:56:00:00:00 - 00:50:56:3F:FF:FF
	b[0] &= 0x3F
	return fmt.Sprintf("00:50:56:%02x:%02x:%02x", b[0], b[1], b[2]), nil
}

// regenerateVMMACAndUUID strips old MAC/UUID entries from the .vmx file and assigns a fresh unique static MAC
// so VMware's DHCP server never hands out a duplicate lease to cloned nodes.
func regenerateVMMACAndUUID(vmxPath string) error {
	if strings.TrimSpace(vmxPath) == "" {
		return nil
	}

	raw, err := os.ReadFile(vmxPath)
	if err != nil {
		return fmt.Errorf("read vmx %s: %w", vmxPath, err)
	}

	newMAC, err := generateStaticVMwareMAC()
	if err != nil {
		return err
	}

	lines := strings.Split(string(raw), "\n")
	filtered := make([]string, 0, len(lines)+3)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)

		if strings.HasPrefix(lower, "ethernet0.generatedaddress") ||
			strings.HasPrefix(lower, "ethernet0.address") ||
			strings.HasPrefix(lower, "ethernet0.addresstype") ||
			strings.HasPrefix(lower, "uuid.bios") ||
			strings.HasPrefix(lower, "uuid.location") {
			continue
		}
		filtered = append(filtered, line)
	}

	filtered = append(filtered,
		`ethernet0.addressType = "static"`,
		fmt.Sprintf(`ethernet0.address = "%s"`, newMAC),
	)

	return os.WriteFile(vmxPath, []byte(strings.Join(filtered, "\n")), 0644)
}

func findVmrunBinary() string {
	if p, err := exec.LookPath("vmrun"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		candidates := []string{
			`C:\Program Files (x86)\VMware\VMware Workstation\vmrun.exe`,
			`C:\Program Files\VMware\VMware Workstation\vmrun.exe`,
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	return ""
}

// resetGuestMachineIDAndDHCP attempts to regenerate /etc/machine-id and renew DHCP lease inside the guest via vmrun.
func resetGuestMachineIDAndDHCP(ctx context.Context, vmxPath, sshUser, sshPass string) error {
	vmrun := findVmrunBinary()
	if vmrun == "" || vmxPath == "" || sshUser == "" || sshPass == "" {
		return fmt.Errorf("vmrun or guest credentials unavailable")
	}

	script := "rm -f /etc/machine-id /var/lib/dbus/machine-id && systemd-machine-id-setup && (netplan apply || systemctl restart systemd-networkd || dhclient -r && dhclient)"
	cmd := exec.CommandContext(ctx, vmrun,
		"-T", "ws",
		"-gu", sshUser,
		"-gp", sshPass,
		"runProgramInGuest",
		vmxPath,
		"/bin/sh",
		"-c",
		script,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("vmrun guest script failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}
