package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func vdSetup(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 || !have("losetup") || !have("mkfs.ext4") {
		t.Skip("needs root, losetup and mkfs.ext4")
	}
	allowTmpMounts(t)
	dir := setup(t, "")
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0o755)
	t.Setenv("FSTABCTL_HOME", home)
	old := vdStatePath
	vdStatePath = filepath.Join(dir, "vdisks.json")
	t.Cleanup(func() { vdStatePath = old })
	return dir
}

func TestVdiskImgCreateMountDetachStartup(t *testing.T) {
	dir := vdSetup(t)
	img := filepath.Join(dir, "data.img")
	mp := filepath.Join(dir, "mnt", "vd")
	t.Cleanup(func() { exec.Command("umount", mp).Run() })

	code, out := runOp(t, false, "vdisk", "create", img, "--size", "64M", "--label", "Data", "--mountpoint", mp)
	if code != 0 || lexists(img) || !strings.Contains(out, "dry run") {
		t.Fatalf("preview: %d\n%s", code, out)
	}
	code, out = runOp(t, true, "vdisk", "create", img, "--size", "64M", "--label", "Data", "--mountpoint", mp)
	if code != 0 || !mountedPoints()[mp] || readLabel(img) != "Data" {
		t.Fatalf("create: %d\n%s", code, out)
	}
	if st := loadSettings(); len(st.VirtualDisks) != 1 || st.VirtualDisks[0] != img {
		t.Errorf("not remembered: %+v", st.VirtualDisks)
	}
	f, _ := loadFstab()
	list := vdiskState(f.Entries())
	if len(list) != 1 || list[0].Mount != mp || list[0].Virtual != 64*MiB || list[0].OnDisk >= 64*MiB {
		t.Fatalf("state: %+v", list)
	}
	if code, out := runOp(t, true, "vdisk", "delete", img); code == 0 || !strings.Contains(out, "unmount it first") {
		t.Fatalf("delete while mounted: %s", out)
	}
	if code, out := runOp(t, true, "vdisk", "detach", mp); code != 0 || mountedPoints()[mp] || lexists(mp) {
		t.Fatalf("detach: %d\n%s", code, out)
	}
	// at startup: an fstab line, mounted through it
	code, out = runOp(t, true, "vdisk", "attach", img, "--startup", "--mountpoint", mp)
	if code != 0 || !mountedPoints()[mp] {
		t.Fatalf("startup: %d\n%s", code, out)
	}
	b, _ := os.ReadFile(os.Getenv("FSTABCTL_FSTAB"))
	if !strings.Contains(string(b), img) || !strings.Contains(string(b), "loop,nofail") {
		t.Fatalf("fstab: %s", b)
	}
	if code, out := runOp(t, true, "vdisk", "detach", img); code != 0 || !strings.Contains(out, "next startup") {
		t.Fatalf("detach startup disk: %d\n%s", code, out)
	}
	if code, out := runOp(t, true, "vdisk", "delete", img); code == 0 || !strings.Contains(out, "in fstab") {
		t.Fatalf("delete while in fstab: %s", out)
	}
	os.WriteFile(os.Getenv("FSTABCTL_FSTAB"), []byte(""), 0o644)
	if code, out := runOp(t, true, "vdisk", "delete", img); code != 0 || lexists(img) {
		t.Fatalf("delete: %d\n%s", code, out)
	}
}

func TestVdiskPartitionedImageAndFixedVHD(t *testing.T) {
	dir := vdSetup(t)
	if !have("sfdisk") || !have("qemu-img") {
		t.Skip("needs sfdisk and qemu-img")
	}
	// a VHDX with a GPT partition holding ext4, converted to raw and to a fixed VHD (both mount without qemu-nbd)
	vhdx := filepath.Join(dir, "disk.vhdx")
	code, out := runOp(t, true, "vdisk", "create", vhdx, "--size", "64M", "--fs", "ext4", "--label", "Inner", "--no-mount")
	if code != 0 {
		t.Fatalf("create vhdx: %d\n%s", code, out)
	}
	if o, _ := exec.Command("qemu-img", "info", vhdx).Output(); !strings.Contains(string(o), "file format: vhdx") {
		t.Fatalf("not vhdx: %s", o)
	}
	raw := filepath.Join(dir, "disk.img")
	fixed := filepath.Join(dir, "fixed.vhd")
	exec.Command("qemu-img", "convert", "-O", "raw", vhdx, raw).Run()
	exec.Command("qemu-img", "convert", "-f", "raw", "-O", "vpc", "-o", "subformat=fixed", raw, fixed).Run()
	if !vhdFixed(fixed) {
		t.Fatal("fixed VHD not recognised")
	}
	parts := partitionsOf(raw)
	if len(parts) != 1 || parts[0].Start != MiB || fsTypeAt(raw, parts[0].Start) != "ext4" {
		t.Fatalf("partition: %+v", parts)
	}
	for _, img := range []string{raw, fixed} {
		mp := filepath.Join(dir, "m-"+filepath.Base(img))
		t.Cleanup(func() { exec.Command("umount", mp).Run() })
		code, out := runOp(t, true, "vdisk", "attach", img, "--mountpoint", mp)
		if code != 0 || !mountedPoints()[mp] {
			t.Fatalf("attach %s: %d\n%s", img, code, out)
		}
		if code, out := runOp(t, true, "vdisk", "detach", img); code != 0 {
			t.Fatalf("detach %s: %s", img, out)
		}
	}
	// the startup line for a partitioned image carries the offset
	mp := filepath.Join(dir, "boot-mounted")
	t.Cleanup(func() { exec.Command("umount", mp).Run() })
	if code, out := runOp(t, true, "vdisk", "attach", raw, "--startup", "--mountpoint", mp); code != 0 {
		t.Fatalf("startup partitioned: %s", out)
	}
	b, _ := os.ReadFile(os.Getenv("FSTABCTL_FSTAB"))
	if !strings.Contains(string(b), "offset=1048576") {
		t.Fatalf("fstab: %s", b)
	}
}

func TestVdiskRefusals(t *testing.T) {
	dir := setup(t, "")
	vhdx := filepath.Join(dir, "x.vhdx")
	os.WriteFile(vhdx, []byte("not really"), 0o644)
	cases := [][]string{
		{"vdisk", "create", filepath.Join(dir, "a.iso"), "--size", "1G"},
		{"vdisk", "create", filepath.Join(dir, "noext"), "--size", "1G"},
		{"vdisk", "create", "/etc/a.img", "--size", "1G"},
		{"vdisk", "create", filepath.Join(dir, "a.img"), "--size", "10M"},
		{"vdisk", "create", filepath.Join(dir, "a.img"), "--size", "100M", "--fs", "xfs"},
		{"vdisk", "create", filepath.Join(dir, "a.img"), "--size", "1G", "--fs", "zfs"},
		{"vdisk", "create", filepath.Join(dir, "a.vhd"), "--size", "3T"},
		{"vdisk", "create", filepath.Join(dir, "a.vhdx"), "--size", "1G", "--startup"},
		{"vdisk", "attach", vhdx, "--startup"},
		{"vdisk", "attach", filepath.Join(dir, "missing.img")},
		{"vdisk", "detach", filepath.Join(dir, "missing.img")},
		{"vdisk", "delete", "/etc/passwd"},
		{"vdisk", "nonsense"},
	}
	for _, c := range cases {
		if code, out := runOp(t, false, c...); code == 0 {
			t.Errorf("%v should be refused\n%s", c, out)
		}
	}
	if !lexists("/etc/passwd") {
		t.Fatal("!!")
	}
	if p, _ := choosePart([]vdPart{{1, MiB, 100 * MiB, "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"}, {2, 101 * MiB, 16 * MiB, "E3C9E316-0B5C-4DB8-817D-F92DF00215AE"},
		{3, 117 * MiB, 900 * MiB, "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"}}, 0); p == nil || p.N != 3 {
		t.Errorf("should pick the Windows data partition, got %+v", p)
	}
}
