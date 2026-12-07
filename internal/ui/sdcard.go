package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dns/photo-viewer/internal/tools"
)

// blockDevice mirrors the relevant subset of `lsblk -J` output. lsblk reports
// rm/hotplug as booleans on modern util-linux but as integers on older builds,
// so we accept both via flexibleBool.
type blockDevice struct {
	Name       string        `json:"name"`
	Path       string        `json:"path"`
	Size       string        `json:"size"`
	Type       string        `json:"type"`
	FSType     string        `json:"fstype"`
	Mountpoint string        `json:"mountpoint"`
	Label      string        `json:"label"`
	Vendor     string        `json:"vendor"`
	Model      string        `json:"model"`
	RM         flexibleBool  `json:"rm"`
	Hotplug    flexibleBool  `json:"hotplug"`
	Tran       string        `json:"tran"`
	PartType   string        `json:"parttype"`
	Children   []blockDevice `json:"children"`
}

type flexibleBool bool

func (f *flexibleBool) UnmarshalJSON(b []byte) error {
	switch strings.TrimSpace(string(b)) {
	case "true", "1", "\"1\"", "\"true\"":
		*f = true
	default:
		*f = false
	}
	return nil
}

// removableDevice is a flattened, mountable entry presented to the user.
type removableDevice struct {
	Path       string // /dev/sdb1
	Size       string
	FSType     string
	Label      string
	Vendor     string
	Model      string
	Mountpoint string // "" when not mounted
	// Internal is set for a device on a fixed (non-removable) disk. Mounting
	// one usually needs an administrator, so the picker may ask for a password.
	Internal bool
}

func (d removableDevice) Display() string {
	parts := []string{d.Path}
	if d.Size != "" {
		parts = append(parts, d.Size)
	}
	if d.Label != "" {
		parts = append(parts, fmt.Sprintf("%q", d.Label))
	}
	if d.FSType != "" {
		parts = append(parts, d.FSType)
	}
	desc := strings.TrimSpace(strings.Join([]string{d.Vendor, d.Model}, " "))
	if desc != "" {
		parts = append(parts, "— "+desc)
	}
	if d.Internal {
		parts = append(parts, "(internal)")
	}
	if d.Mountpoint != "" {
		parts = append(parts, "(mounted at "+d.Mountpoint+")")
	}
	return strings.Join(parts, "  ")
}

// lsblkPath resolves lsblk once; the watcher may call listRemovableDevices on every uevent burst or poll tick (U4-10).
var lsblkPath = sync.OnceValues(func() (string, error) { return exec.LookPath("lsblk") })

// listRemovableDevices returns every partition (or whole-disk filesystem) on
// a removable disk: rm=1, hotplug=1, or transport in {usb, mmc, sd, usbas}.
// The SD-card watcher prompts for these.
func listRemovableDevices() ([]removableDevice, error) { return listBlockDevices(false) }

// listMountableDevices is what the import picker offers: every removable
// filesystem (mounted or not) plus every unmounted filesystem on a fixed disk
// — a second internal drive, a SATA dock lsblk does not flag as hotplug.
func listMountableDevices() ([]removableDevice, error) { return listBlockDevices(true) }

func listBlockDevices(internal bool) ([]removableDevice, error) {
	path, err := lsblkPath()
	if err != nil {
		return nil, fmt.Errorf("lsblk not found: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := tools.Run(ctx, nil, path, "-J", "-o", "NAME,PATH,SIZE,TYPE,FSTYPE,MOUNTPOINT,LABEL,VENDOR,MODEL,RM,HOTPLUG,TRAN,PARTTYPE")
	if err != nil {
		return nil, err
	}
	return parseBlockDevices(out, internal)
}

// parseBlockDevices turns `lsblk -J` output into the mountable entries. With
// internal false only removable disks are listed; with it true, unmounted
// filesystems on fixed disks are added (mounted ones are the system's own).
func parseBlockDevices(out []byte, internal bool) ([]removableDevice, error) {
	var parsed struct {
		Blockdevices []blockDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("parse lsblk output: %w", err)
	}
	var devices []removableDevice
	for _, top := range parsed.Blockdevices {
		removable := bool(top.RM) || bool(top.Hotplug) || isRemovableTransport(top.Tran)
		switch {
		case removable:
			collectMountable(top, top, &devices)
		case internal && top.Type != "loop" && !strings.HasPrefix(top.Name, "zram"):
			var all []removableDevice
			collectMountable(top, top, &all)
			for _, d := range all {
				if d.Mountpoint == "" {
					d.Internal = true
					devices = append(devices, d)
				}
			}
		}
	}
	return devices, nil
}

// unmountableFS are filesystem signatures that hold no mountable filesystem
// themselves: containers (LUKS, LVM, RAID members) and swap.
var unmountableFS = map[string]bool{
	"swap": true, "crypto_luks": true, "lvm2_member": true, "linux_raid_member": true,
	"zfs_member": true, "bcache": true, "bitlocker": true, "ddf_raid_member": true,
	"isw_raid_member": true, "vmfs_volume_member": true,
}

// systemPartTypes are partition types that never hold photos: the EFI system
// partition, BIOS boot, and Windows' reserved and recovery partitions (GPT
// GUIDs, plus the MBR EFI type).
var systemPartTypes = map[string]bool{
	"c12a7328-f81f-11d2-ba4b-00a0c93ec93b": true, // EFI system
	"21686148-6449-6e6f-744e-656564454649": true, // BIOS boot
	"e3c9e316-0b5c-4db8-817d-f92df00215ae": true, // Microsoft reserved
	"de94bba4-06d1-4d40-a16a-bfd50179d6ac": true, // Windows recovery
	"0xef":                                 true, // EFI (MBR)
}

func isRemovableTransport(t string) bool {
	switch strings.ToLower(t) {
	case "usb", "usbas", "mmc", "sd":
		return true
	}
	return false
}

func collectMountable(parent, dev blockDevice, out *[]removableDevice) {
	if strings.EqualFold(dev.Mountpoint, "[SWAP]") {
		return
	}
	hasMountableChildren := false
	for _, ch := range dev.Children {
		if ch.FSType != "" || len(ch.Children) > 0 {
			hasMountableChildren = true
			break
		}
	}
	if !hasMountableChildren && dev.FSType != "" && dev.Type != "crypt" &&
		!unmountableFS[strings.ToLower(dev.FSType)] && !systemPartTypes[strings.ToLower(dev.PartType)] {
		*out = append(*out, removableDevice{
			Path:       devicePath(dev),
			Size:       dev.Size,
			FSType:     dev.FSType,
			Label:      dev.Label,
			Vendor:     strings.TrimSpace(coalesce(dev.Vendor, parent.Vendor)),
			Model:      strings.TrimSpace(coalesce(dev.Model, parent.Model)),
			Mountpoint: dev.Mountpoint,
		})
	}
	for _, ch := range dev.Children {
		collectMountable(parent, ch, out)
	}
}

func devicePath(d blockDevice) string {
	if d.Path != "" {
		return d.Path
	}
	return "/dev/" + d.Name
}

func coalesce(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// errMountNeedsAuth reports that polkit refused a non-interactive udisks
// mount: the device (typically on an internal disk) needs an administrator.
var errMountNeedsAuth = errors.New("mounting this device needs an administrator password")

// errBadPassword reports that sudo rejected the password.
var errBadPassword = errors.New("sudo: wrong password")

// mountDevice mounts dev via udisksctl (PolicyKit, no password prompt) and
// returns the mount path. A polkit refusal is errMountNeedsAuth, so the
// caller can ask for a password and retry with mountDeviceAsRoot.
func mountDevice(ctx context.Context, devPath string) (string, error) {
	if !tools.Udisksctl() {
		return "", fmt.Errorf("udisksctl not available — install udisks2 to mount removable media without root")
	}
	out, err := tools.Run(ctx, nil, "udisksctl", "mount", "-b", devPath, "--no-user-interaction")
	if err != nil {
		if notAuthorized(err) {
			return "", errMountNeedsAuth
		}
		return "", err
	}
	return parseUdisksMount(string(out))
}

// parseUdisksMount reads the mount path from udisksctl's
// "Mounted /dev/sdb1 at /run/media/user/SDCARD" (with optional trailing dot).
func parseUdisksMount(text string) (string, error) {
	if _, after, ok := strings.Cut(text, " at "); ok {
		if mount := strings.TrimRight(strings.TrimSpace(after), ".\n\r "); mount != "" {
			return mount, nil
		}
	}
	return "", fmt.Errorf("could not parse udisksctl output: %s", strings.TrimSpace(text))
}

// notAuthorized reports whether a udisksctl failure is a polkit refusal
// (org.freedesktop.UDisks2.Error.NotAuthorized*).
func notAuthorized(err error) bool {
	var te *tools.Error
	if !errors.As(err, &te) {
		return false
	}
	low := strings.ToLower(te.Stderr)
	return strings.Contains(low, "notauthorized") || strings.Contains(low, "not authorized")
}

func unmountDevice(ctx context.Context, devPath string) error {
	if !tools.Udisksctl() {
		return fmt.Errorf("udisksctl not available")
	}
	_, err := tools.Run(ctx, nil, "udisksctl", "unmount", "-b", devPath, "--no-user-interaction")
	return err
}

// rootAuth holds the sudo password a device was mounted with, so the same
// password can unmount it once the import is done. It is a pointer in sdMount
// to keep that struct comparable; wipe zeroes the password.
type rootAuth struct{ pw []byte }

func (a *rootAuth) wipe() {
	if a != nil {
		clear(a.pw)
		a.pw = nil
	}
}

// ownerOptionFS are filesystems without Unix ownership: mounted by root they
// would be read-only to the user unless uid/gid are given.
var ownerOptionFS = map[string]bool{
	"vfat": true, "msdos": true, "exfat": true, "ntfs": true, "ntfs3": true,
	"hfsplus": true, "iso9660": true, "udf": true,
}

// runSudo runs args as root through `sudo -S`, feeding it the password on
// stdin. -k ignores any cached credential so the password is always checked,
// and -p "" keeps sudo's prompt out of the error text.
func runSudo(ctx context.Context, password []byte, args ...string) error {
	stdin := make([]byte, 0, len(password)+1)
	stdin = append(append(stdin, password...), '\n')
	defer clear(stdin)
	_, err := tools.Run(ctx, bytes.NewReader(stdin), "sudo", append([]string{"-S", "-k", "-p", "", "--"}, args...)...)
	var te *tools.Error
	if err != nil && errors.As(err, &te) {
		low := strings.ToLower(te.Stderr)
		switch {
		case strings.Contains(low, "incorrect password") || strings.Contains(low, "try again") ||
			strings.Contains(low, "no password was provided"):
			return errBadPassword
		case strings.Contains(low, "not in the sudoers") || strings.Contains(low, "not allowed to"):
			return fmt.Errorf("your user may not use sudo: %s", firstLine(te.Stderr))
		}
	}
	return err
}

func firstLine(s string) string {
	first, _, _ := strings.Cut(s, "\n")
	return first
}

// mountDeviceAsRoot mounts dev with sudo under /run/media/<user>/<label>, the
// place udisks would use, and returns the mount path. Filesystems without Unix
// ownership are mounted as the user so imports can delete their sources.
func mountDeviceAsRoot(ctx context.Context, dev removableDevice, password []byte) (string, error) {
	if _, err := exec.LookPath("sudo"); err != nil {
		return "", fmt.Errorf("sudo not available: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	dir := freeMountDir(filepath.Join("/run/media", u.Username), mountName(dev))
	if err := runSudo(ctx, password, "mkdir", "-p", "--", dir); err != nil {
		return "", err
	}
	opts := "nosuid,nodev"
	if ownerOptionFS[strings.ToLower(dev.FSType)] {
		opts += ",uid=" + strconv.Itoa(os.Getuid()) + ",gid=" + strconv.Itoa(os.Getgid())
	}
	if err := runSudo(ctx, password, "mount", "-o", opts, "--", dev.Path, dir); err != nil {
		_ = runSudo(context.WithoutCancel(ctx), password, "rmdir", "--", dir)
		return "", err
	}
	return dir, nil
}

// unmountDeviceAsRoot undoes mountDeviceAsRoot: unmount, then remove the
// mount directory it created.
func unmountDeviceAsRoot(ctx context.Context, mountPath string, password []byte) error {
	if err := runSudo(ctx, password, "umount", "--", mountPath); err != nil {
		return err
	}
	_ = runSudo(ctx, password, "rmdir", "--", mountPath)
	return nil
}

// mountName is the mount directory name for dev: its label, else its kernel
// name, made safe as a single path element.
func mountName(dev removableDevice) string {
	name := strings.Map(func(r rune) rune {
		if r == '/' || r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, strings.TrimSpace(dev.Label))
	name = strings.TrimLeft(name, ".")
	if name == "" {
		name = filepath.Base(dev.Path)
	}
	return name
}

// freeMountDir returns base/name, or base/name_N for the first N that does not
// exist yet, so a mount never lands on top of another one. A path it cannot
// stat (base not traversable) is returned as is; mkdir then decides.
func freeMountDir(base, name string) string {
	dir := filepath.Join(base, name)
	for n := 2; ; n++ {
		if _, err := os.Lstat(dir); err != nil {
			return dir
		}
		dir = filepath.Join(base, name+"_"+strconv.Itoa(n))
	}
}
