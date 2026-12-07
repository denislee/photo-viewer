package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// lsblkFixture is an `lsblk -J` snapshot with a system NVMe disk (EFI +
// LUKS-backed root, both in use), a second internal SATA disk with an
// unmounted ext4 data partition, a Windows recovery partition and an
// unmounted LVM member, a USB card reader with a mounted and an unmounted
// partition, plus zram swap and a loop device.
const lsblkFixture = `{"blockdevices":[
 {"name":"zram0","path":"/dev/zram0","type":"disk","fstype":"swap","mountpoint":"[SWAP]","rm":false,"hotplug":false},
 {"name":"loop0","path":"/dev/loop0","type":"loop","fstype":"squashfs","mountpoint":null,"rm":false,"hotplug":false},
 {"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","rm":false,"hotplug":false,"tran":"nvme","children":[
  {"name":"nvme0n1p1","path":"/dev/nvme0n1p1","type":"part","fstype":"vfat","mountpoint":"/boot","parttype":"c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
  {"name":"nvme0n1p2","path":"/dev/nvme0n1p2","type":"part","fstype":"crypto_LUKS","children":[
   {"name":"root","path":"/dev/mapper/root","type":"crypt","fstype":"btrfs","mountpoint":"/home"}]}]},
 {"name":"sda","path":"/dev/sda","type":"disk","rm":0,"hotplug":0,"tran":"sata","model":"Samsung SSD","children":[
  {"name":"sda1","path":"/dev/sda1","type":"part","fstype":"ext4","label":"Photos","mountpoint":null},
  {"name":"sda2","path":"/dev/sda2","type":"part","fstype":"ntfs","mountpoint":null,"parttype":"DE94BBA4-06D1-4D40-A16A-BFD50179D6AC"},
  {"name":"sda3","path":"/dev/sda3","type":"part","fstype":"LVM2_member","mountpoint":null},
  {"name":"sda4","path":"/dev/sda4","type":"part","fstype":"ext4","mountpoint":"/srv"}]},
 {"name":"sdb","path":"/dev/sdb","type":"disk","rm":true,"hotplug":true,"tran":"usb","vendor":"Generic","children":[
  {"name":"sdb1","path":"/dev/sdb1","type":"part","fstype":"exfat","label":"CARD","mountpoint":"/run/media/u/CARD"},
  {"name":"sdb2","path":"/dev/sdb2","type":"part","fstype":"crypto_LUKS","mountpoint":null},
  {"name":"sdb3","path":"/dev/sdb3","type":"part","fstype":"vfat","mountpoint":null}]}
]}`

func devicePaths(devs []removableDevice) []string {
	var out []string
	for _, d := range devs {
		out = append(out, d.Path)
	}
	return out
}

// TestParseBlockDevicesRemovableOnly is the watcher's view: only the card
// reader's filesystems, mounted or not, and never a LUKS container.
func TestParseBlockDevicesRemovableOnly(t *testing.T) {
	devs, err := parseBlockDevices([]byte(lsblkFixture), false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := devicePaths(devs), []string{"/dev/sdb1", "/dev/sdb3"}; !slices.Equal(got, want) {
		t.Errorf("removable = %v, want %v", got, want)
	}
	for _, d := range devs {
		if d.Internal {
			t.Errorf("%s marked internal", d.Path)
		}
	}
}

// TestParseBlockDevicesIncludesUnmountedInternal is the picker's view: the
// removable devices plus unmounted data filesystems on fixed disks, skipping
// mounted system partitions, containers, recovery/EFI partitions, loop and
// zram.
func TestParseBlockDevicesIncludesUnmountedInternal(t *testing.T) {
	devs, err := parseBlockDevices([]byte(lsblkFixture), true)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := devicePaths(devs), []string{"/dev/sda1", "/dev/sdb1", "/dev/sdb3"}; !slices.Equal(got, want) {
		t.Fatalf("mountable = %v, want %v", got, want)
	}
	if !devs[0].Internal || devs[0].Label != "Photos" || devs[0].Model != "Samsung SSD" {
		t.Errorf("sda1 = %+v, want internal, labelled Photos, model from its disk", devs[0])
	}
	if !strings.Contains(devs[0].Display(), "(internal)") {
		t.Errorf("Display() = %q, want it to say internal", devs[0].Display())
	}
}

func TestMountName(t *testing.T) {
	for _, tc := range []struct {
		dev  removableDevice
		want string
	}{
		{removableDevice{Path: "/dev/sda1", Label: "Photos"}, "Photos"},
		{removableDevice{Path: "/dev/sda1", Label: "../a/b"}, "_a_b"},
		{removableDevice{Path: "/dev/sda1", Label: "  "}, "sda1"},
		{removableDevice{Path: "/dev/sda1", Label: ".."}, "sda1"},
	} {
		if got := mountName(tc.dev); got != tc.want {
			t.Errorf("mountName(%q) = %q, want %q", tc.dev.Label, got, tc.want)
		}
	}
}

// TestFreeMountDirSkipsTaken checks a mount never lands on an existing path.
func TestFreeMountDirSkipsTaken(t *testing.T) {
	base := t.TempDir()
	if got := freeMountDir(base, "CARD"); got != filepath.Join(base, "CARD") {
		t.Errorf("free = %q", got)
	}
	for _, n := range []string{"CARD", "CARD_2"} {
		if err := os.Mkdir(filepath.Join(base, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := freeMountDir(base, "CARD"); got != filepath.Join(base, "CARD_3") {
		t.Errorf("taken = %q, want CARD_3", got)
	}
}

// fakeSudo puts a `sudo` script on PATH that checks the password read from
// stdin against "s3cret" and logs the command it would run as root.
func fakeSudo(t *testing.T) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "log")
	script := `#!/bin/sh
while [ "$1" != "--" ]; do shift; done; shift
read -r pw
if [ "$pw" != "s3cret" ]; then echo "sudo: 1 incorrect password attempt" >&2; exit 1; fi
echo "$*" >> "` + logPath + `"
`
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

// TestRunSudo checks the password reaches sudo on stdin, the command follows
// "--", and a rejected password is errBadPassword.
func TestRunSudo(t *testing.T) {
	logPath := fakeSudo(t)
	ctx := context.Background()
	if err := runSudo(ctx, []byte("s3cret"), "umount", "--", "/run/media/u/X"); err != nil {
		t.Fatalf("runSudo: %v", err)
	}
	if b, _ := os.ReadFile(logPath); strings.TrimSpace(string(b)) != "umount -- /run/media/u/X" {
		t.Errorf("ran %q", b)
	}
	if err := runSudo(ctx, []byte("nope"), "true"); !errors.Is(err, errBadPassword) {
		t.Errorf("wrong password: err = %v, want errBadPassword", err)
	}
}

// TestMountAsRootOwnerOptions checks a FAT-family filesystem is mounted as the
// user (so Delete source works) and ext4 is not.
func TestMountAsRootOwnerOptions(t *testing.T) {
	logPath := fakeSudo(t)
	ctx := context.Background()
	for _, fs := range []string{"exfat", "ext4"} {
		if _, err := mountDeviceAsRoot(ctx, removableDevice{Path: "/dev/sdz1", FSType: fs, Label: "L"}, []byte("s3cret")); err != nil {
			t.Fatalf("%s: %v", fs, err)
		}
	}
	b, _ := os.ReadFile(logPath)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var mounts []string
	for _, l := range lines {
		if strings.HasPrefix(l, "mount ") {
			mounts = append(mounts, l)
		}
	}
	if len(mounts) != 2 || !strings.Contains(mounts[0], ",uid=") || strings.Contains(mounts[1], "uid=") {
		t.Errorf("mounts = %q, want uid= only on exfat", mounts)
	}
}

// TestMountNeedsPasswordThenSudo walks the picker flow: polkit refuses, the
// device waits for a password, a wrong one keeps it waiting, the right one
// mounts it with sudo, and the import's cleanup unmounts it with that same
// password before wiping it.
func TestMountNeedsPasswordThenSudo(t *testing.T) {
	stubMounts(t, func(context.Context, string) (string, error) { return "", errMountNeedsAuth })
	origMount, origUnmount := mountAsRootFn, unmountAsRootFn
	t.Cleanup(func() { mountAsRootFn, unmountAsRootFn = origMount, origUnmount })
	var unmountedWith []string
	mountAsRootFn = func(_ context.Context, dev removableDevice, pw []byte) (string, error) {
		if string(pw) != "s3cret" {
			return "", errBadPassword
		}
		return "/run/media/u/" + mountName(dev), nil
	}
	unmountAsRootFn = func(_ context.Context, mount string, pw []byte) error {
		unmountedWith = append(unmountedWith, mount+":"+string(pw))
		return nil
	}

	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.mu.Unlock()
	dev := removableDevice{Path: "/dev/sda1", Label: "Photos", Internal: true}

	v.handleSDDeviceClick(dev)
	v.mu.Lock()
	waiting := v.sdAuthDev != nil && v.sdAuthDev.Path == dev.Path && v.sdShown
	v.mu.Unlock()
	if !waiting {
		t.Fatal("polkit refusal did not ask for a password")
	}

	v.mountAndAdd(dev, []byte("wrong"))
	v.mu.Lock()
	waiting = v.sdAuthDev != nil && len(v.sdMounts) == 0
	v.mu.Unlock()
	if !waiting {
		t.Fatal("wrong password should keep the device waiting, unmounted")
	}

	pw := []byte("s3cret")
	v.mountAndAdd(dev, pw)
	v.mu.Lock()
	mounts := slices.Clone(v.sdMounts)
	dirs := slices.Clone(v.importDirs)
	authDev := v.sdAuthDev
	v.mu.Unlock()
	if authDev != nil || len(mounts) != 1 || mounts[0].auth == nil || !slices.Equal(dirs, []string{"/run/media/u/Photos"}) {
		t.Fatalf("after sudo mount: authDev=%v mounts=%+v dirs=%v", authDev, mounts, dirs)
	}

	v.unmountAll(mounts) // what Close / the run's cleanup call
	if len(unmountedWith) != 1 {
		t.Fatalf("unmounted %v, want one sudo unmount", unmountedWith)
	}
	if unmountedWith[0] != "/run/media/u/Photos:s3cret" {
		t.Errorf("unmounted with %q", unmountedWith[0])
	}
	if mounts[0].auth.pw != nil || slices.ContainsFunc(pw, func(b byte) bool { return b != 0 }) {
		t.Error("password not wiped after unmount")
	}
}
