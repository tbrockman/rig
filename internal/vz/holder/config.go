//go:build darwin

package holder

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/Code-Hex/vz/v3"

	"github.com/tbrockman/rig/internal/guestd"
	rvz "github.com/tbrockman/rig/internal/vz"
)

// Defaults for a VM whose record names no size, as `rig new` has.
const (
	defaultCPUs   = 4
	defaultMemory = 8 << 30
)

// VolumeSerial is the virtio serial a volume's disk carries, which the guest
// finds it by: at most 20 bytes, so a hash of the name.
func VolumeSerial(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "rigvol-" + hex.EncodeToString(sum[:6])
}

// Sizes says how much of this Mac a record asks for, checked against what
// the framework allows.
func Sizes(r *rvz.Record) (cpus uint, mem uint64, err error) {
	cpus, mem = defaultCPUs, defaultMemory
	if v := r.Config["limits.cpu"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return 0, 0, fmt.Errorf("limits.cpu is %q: on a Mac it is a count of CPUs; a set of host CPUs cannot be pinned", v)
		}
		cpus = uint(n)
	}
	if v := r.Config["limits.memory"]; v != "" {
		n, err := rvz.ParseSize(v)
		if err != nil {
			return 0, 0, fmt.Errorf("limits.memory: %w", err)
		}
		mem = uint64(n)
	}
	if max := vz.VirtualMachineConfigurationMaximumAllowedCPUCount(); cpus > max {
		return 0, 0, fmt.Errorf("limits.cpu is %d, and this Mac gives a VM at most %d", cpus, max)
	}
	if min := vz.VirtualMachineConfigurationMinimumAllowedCPUCount(); cpus < min {
		cpus = min
	}
	if max := vz.VirtualMachineConfigurationMaximumAllowedMemorySize(); mem > max {
		return 0, 0, fmt.Errorf("limits.memory is %s, and this Mac gives a VM at most %s", rvz.FormatSize(int64(mem)), rvz.FormatSize(int64(max)))
	}
	mem -= mem % (1 << 20) // the framework wants whole MiB
	return cpus, mem, nil
}

// share fills the guest's read-only share with rig-guestd for its system.
// What it needs to know at boot comes over its heartbeat instead: a macOS
// guest can run a program on the share, but read nothing there (its
// privacy controls take it for a network volume, which no one is there to
// allow).
func share(dir string, r *rvz.Record) error {
	sh := filepath.Join(dir, rvz.ShareDir)
	if err := os.MkdirAll(sh, 0o755); err != nil {
		return err
	}
	goos := "linux"
	if r.OS == rvz.OSMacOS {
		goos = "darwin"
	}
	bin, err := guestdFor(goos, runtime.GOARCH)
	if err != nil {
		return err
	}
	// One an older rig left there is not read by this one's rig-guestd.
	_ = os.Remove(filepath.Join(sh, "boot.json"))
	return writeFile(filepath.Join(sh, "rig-guestd"), bin, 0o755)
}

func writeFile(path string, b []byte, mode fs.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// volumes are the record's volume devices, as the guest's boot.json names
// them and as disks to attach.
func volumes(s *rvz.Store, r *rvz.Record) ([]guestd.Volume, []string, error) {
	var vols []guestd.Volume
	var paths []string
	for name, d := range r.Devices {
		if !strings.HasPrefix(name, "rig-vol-") || d.Type() != "disk" {
			continue
		}
		src := d["source"]
		p := s.VolumePath(src)
		if _, err := os.Stat(p); err != nil {
			return nil, nil, fmt.Errorf("volume %s: %w", src, err)
		}
		meta, err := s.Volume(src)
		if err != nil {
			return nil, nil, err
		}
		vols = append(vols, guestd.Volume{Name: src, Serial: VolumeSerial(src), Target: d["path"], Owner: meta.Owner})
		paths = append(paths, p)
	}
	return vols, paths, nil
}

// machineID reads the VM's machine identifier, making it at the first start:
// each VM has its own, never its image's, so two made from one image are two
// machines. It is the VM's for good after that.
func machineID(path string, mac bool) (any, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		var data []byte
		if mac {
			id, err := vz.NewMacMachineIdentifier()
			if err != nil {
				return nil, err
			}
			data = id.DataRepresentation()
		} else {
			id, err := vz.NewGenericMachineIdentifier()
			if err != nil {
				return nil, err
			}
			data = id.DataRepresentation()
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	}
	if mac {
		return vz.NewMacMachineIdentifierWithDataPath(path)
	}
	return vz.NewGenericMachineIdentifierWithDataPath(path)
}

// configure builds the VM: its CPUs, memory, platform and boot, its disks,
// its one NIC on nic (nil for none), the share, vsock, entropy and console.
func configure(dir string, r *rvz.Record, nic *os.File, mac string, volPaths []string, serials []string) (*vz.VirtualMachineConfiguration, error) {
	cpus, mem, err := Sizes(r)
	if err != nil {
		return nil, err
	}
	p := func(f string) string { return filepath.Join(dir, f) }
	macOS := r.OS == rvz.OSMacOS
	var boot vz.BootLoader
	if macOS {
		if boot, err = vz.NewMacOSBootLoader(); err != nil {
			return nil, err
		}
	} else {
		var opts []vz.NewEFIVariableStoreOption
		if _, err := os.Stat(p(rvz.EFIFile)); err != nil {
			opts = append(opts, vz.WithCreatingEFIVariableStore())
		}
		vars, err := vz.NewEFIVariableStore(p(rvz.EFIFile), opts...)
		if err != nil {
			return nil, fmt.Errorf("EFI variables: %w", err)
		}
		if boot, err = vz.NewEFIBootLoader(vz.WithEFIVariableStore(vars)); err != nil {
			return nil, err
		}
	}
	c, err := vz.NewVirtualMachineConfiguration(boot, cpus, mem)
	if err != nil {
		return nil, err
	}

	if macOS {
		hw, err := vz.NewMacHardwareModelWithDataPath(p(rvz.HWFile))
		if err != nil {
			return nil, fmt.Errorf("hardware model: %w", err)
		}
		if !hw.Supported() {
			return nil, errors.New("this Mac cannot run the macOS this VM was installed with")
		}
		id, err := machineID(p(rvz.MachineFile), true)
		if err != nil {
			return nil, fmt.Errorf("machine identifier: %w", err)
		}
		aux, err := vz.NewMacAuxiliaryStorage(p(rvz.AuxFile))
		if err != nil {
			return nil, fmt.Errorf("auxiliary storage: %w", err)
		}
		plat, err := vz.NewMacPlatformConfiguration(vz.WithMacHardwareModel(hw),
			vz.WithMacMachineIdentifier(id.(*vz.MacMachineIdentifier)), vz.WithMacAuxiliaryStorage(aux))
		if err != nil {
			return nil, err
		}
		c.SetPlatformVirtualMachineConfiguration(plat)
		// macOS boots only with a display, which nothing shows.
		g, err := vz.NewMacGraphicsDeviceConfiguration()
		if err != nil {
			return nil, err
		}
		disp, err := vz.NewMacGraphicsDisplayConfiguration(1280, 800, 80)
		if err != nil {
			return nil, err
		}
		g.SetDisplays(disp)
		c.SetGraphicsDevicesVirtualMachineConfiguration([]vz.GraphicsDeviceConfiguration{g})
	} else {
		id, err := machineID(p(rvz.MachineFile), false)
		if err != nil {
			return nil, fmt.Errorf("machine identifier: %w", err)
		}
		plat, err := vz.NewGenericPlatformConfiguration(vz.WithGenericMachineIdentifier(id.(*vz.GenericMachineIdentifier)))
		if err != nil {
			return nil, err
		}
		c.SetPlatformVirtualMachineConfiguration(plat)
	}

	var disks []vz.StorageDeviceConfiguration
	for i, path := range append([]string{p(rvz.DiskFile)}, volPaths...) {
		att, err := vz.NewDiskImageStorageDeviceAttachmentWithCacheAndSync(path, false,
			vz.DiskImageCachingModeAutomatic, vz.DiskImageSynchronizationModeFsync)
		if err != nil {
			return nil, fmt.Errorf("disk %s: %w", path, err)
		}
		blk, err := vz.NewVirtioBlockDeviceConfiguration(att)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			if err := blk.SetBlockDeviceIdentifier(serials[i-1]); err != nil {
				return nil, fmt.Errorf("volume serial: %w", err)
			}
		}
		disks = append(disks, blk)
	}
	c.SetStorageDevicesVirtualMachineConfiguration(disks)

	if nic != nil {
		att, err := vz.NewFileHandleNetworkDeviceAttachment(nic)
		if err != nil {
			return nil, err
		}
		dev, err := vz.NewVirtioNetworkDeviceConfiguration(att)
		if err != nil {
			return nil, err
		}
		hw, err := parseMAC(mac)
		if err != nil {
			return nil, err
		}
		m, err := vz.NewMACAddress(hw)
		if err != nil {
			return nil, err
		}
		dev.SetMACAddress(m)
		c.SetNetworkDevicesVirtualMachineConfiguration([]*vz.VirtioNetworkDeviceConfiguration{dev})
	}

	sd, err := vz.NewSharedDirectory(p(rvz.ShareDir), true)
	if err != nil {
		return nil, err
	}
	one, err := vz.NewSingleDirectoryShare(sd)
	if err != nil {
		return nil, err
	}
	fsdev, err := vz.NewVirtioFileSystemDeviceConfiguration("rig")
	if err != nil {
		return nil, err
	}
	fsdev.SetDirectoryShare(one)
	c.SetDirectorySharingDevicesVirtualMachineConfiguration([]vz.DirectorySharingDeviceConfiguration{fsdev})

	sock, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	c.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{sock})
	rng, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	c.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{rng})
	// A Linux guest's kernel writes here (console=hvc0); a macOS guest's
	// rig-guestd does, through /dev/tty.virtio (internal/vz/macos).
	con, err := vz.NewFileSerialPortAttachment(p(rvz.ConsoleFile), true)
	if err != nil {
		return nil, err
	}
	port, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(con)
	if err != nil {
		return nil, err
	}
	c.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{port})
	if ok, err := c.Validate(); !ok || err != nil {
		return nil, fmt.Errorf("the framework refused this VM: %w", err)
	}
	return c, nil
}

// hasNIC says whether the record gives the VM a network: network: none takes
// its NIC away, and with it every way out.
func hasNIC(r *rvz.Record) bool {
	for _, d := range r.Devices {
		if d.Type() == "nic" {
			return true
		}
	}
	return false
}
