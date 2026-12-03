package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runOp(t *testing.T, apply bool, args ...string) (int, string) {
	t.Helper()
	var b bytes.Buffer
	code := RunOp(args, apply, &b)
	return code, b.String()
}

// loopDisk makes a small formatted disk image on a loop device, listed in a fake lsblk.
func loopDisk(t *testing.T, dir, fstype, label string) string {
	t.Helper()
	if os.Geteuid() != 0 || !have("losetup") {
		t.Skip("needs root and losetup")
	}
	img := filepath.Join(dir, "disk.img")
	exec.Command("fallocate", "-l", "64M", img).Run()
	mk := map[string][]string{"ext4": {"mkfs.ext4", "-q", "-L", label}, "vfat": {"mkfs.vfat", "-n", label}}[fstype]
	if !have(mk[0]) {
		t.Skip(mk[0] + " not installed")
	}
	if err := exec.Command(mk[0], append(mk[1:], img)...).Run(); err != nil {
		t.Skip("can't format: " + err.Error())
	}
	o, err := exec.Command("losetup", "--show", "-f", img).Output()
	if err != nil {
		t.Skip("losetup not allowed here")
	}
	loop := strings.TrimSpace(string(o))
	t.Cleanup(func() { exec.Command("losetup", "-d", loop).Run() })
	js := filepath.Join(dir, "lsblk.json")
	os.WriteFile(js, []byte(fmt.Sprintf(`{"blockdevices":[{"name":"%s","path":"%s","type":"part","size":"64M","fstype":%q,"label":%q,"uuid":"u","mountpoints":[null]}]}`,
		filepath.Base(loop), loop, fstype, label)), 0o644)
	t.Setenv("FSTABCTL_LSBLK_JSON", js)
	return loop
}

func allowTmpMounts(t *testing.T) {
	old := mountForbidden
	mountForbidden = nil
	t.Cleanup(func() { mountForbidden = old })
}

func readLabel(dev string) string {
	o, _ := exec.Command("blkid", "-s", "LABEL", "-o", "value", dev).Output()
	if s := strings.TrimSpace(string(o)); s != "" {
		return s
	}
	o, _ = exec.Command("e2label", dev).Output()
	return strings.TrimSpace(string(o))
}

func TestUnmountAndRename(t *testing.T) {
	allowTmpMounts(t)
	dir := setup(t, "")
	loop := loopDisk(t, dir, "ext4", "OLDNAME")
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0o755)
	t.Setenv("FSTABCTL_HOME", home)
	oldMP := filepath.Join(dir, "mnt", "data")
	newMP := filepath.Join(dir, "mnt", "storage")
	os.MkdirAll(oldMP, 0o755)
	fst := os.Getenv("FSTABCTL_FSTAB")
	os.WriteFile(fst, []byte(loop+" "+oldMP+" ext4 defaults,nofail 0 2\n"), 0o644)
	t.Cleanup(func() { exec.Command("umount", newMP).Run(); exec.Command("umount", oldMP).Run() })

	if code, out := runOp(t, true, "mount", oldMP); code != 0 {
		t.Fatalf("mount: %s", out)
	}
	os.MkdirAll(filepath.Join(oldMP, "Music"), 0o755)
	os.Symlink(filepath.Join(oldMP, "Music"), filepath.Join(home, "Music"))

	// unmount preview names the link; a program using it blocks the real unmount
	code, out := runOp(t, false, "umount", oldMP)
	if code != 0 || !strings.Contains(out, "~/Music") || !strings.Contains(out, "dry run") {
		t.Fatalf("umount preview: %d\n%s", code, out)
	}
	sleeper := exec.Command("sleep", "30")
	sleeper.Dir = oldMP
	sleeper.Start()
	time.Sleep(200 * time.Millisecond)
	if code, out := runOp(t, true, "umount", oldMP); code == 0 || !strings.Contains(out, "sleep") {
		t.Fatalf("busy unmount should name sleep: %d\n%s", code, out)
	}
	sleeper.Process.Kill()
	sleeper.Wait()

	// rename the label while mounted (ext4 doesn't need unmounting)
	code, out = runOp(t, true, "rename", "1", "--label", "Music Drive", "--expect", loop)
	if code != 0 || readLabel(loop) != "Music Drive" {
		t.Fatalf("label: %d %q\n%s", code, readLabel(loop), out)
	}
	if !mountedPoints()[oldMP] {
		t.Fatal("label change shouldn't unmount ext4")
	}
	if code, out := runOp(t, false, "rename", "1", "--label", "Seventeen chars!!"); code == 0 || !strings.Contains(out, "up to 16") {
		t.Fatalf("too long: %s", out)
	}

	// a drive type that must be unmounted to rename: unmount, rename, mount again
	saved := labelTools["ext4"]
	tmp := saved
	tmp.needUnmount = true
	labelTools["ext4"] = tmp
	code, out = runOp(t, true, "rename", oldMP, "--label", "Second")
	labelTools["ext4"] = saved
	if code != 0 || readLabel(loop) != "Second" || !mountedPoints()[oldMP] || !strings.Contains(out, "unmounted") {
		t.Fatalf("unmount-rename-mount: %d %q\n%s", code, readLabel(loop), out)
	}

	// move the mount point: unmount, fstab, link, mount again, old folder removed
	code, out = runOp(t, true, "rename", oldMP, "--mountpoint", newMP)
	if code != 0 {
		t.Fatalf("move: %d\n%s", code, out)
	}
	if !mountedPoints()[newMP] || mountedPoints()[oldMP] {
		t.Fatalf("not remounted at the new place\n%s", out)
	}
	if b, _ := os.ReadFile(fst); !strings.Contains(string(b), newMP) {
		t.Fatalf("fstab: %s", b)
	}
	if tgt, _ := os.Readlink(filepath.Join(home, "Music")); tgt != filepath.Join(newMP, "Music") {
		t.Fatalf("link not repointed: %s\n%s", tgt, out)
	}
	if lexists(oldMP) {
		t.Error("old empty folder left behind")
	}

	// unmount for real
	if code, out := runOp(t, true, "umount", newMP); code != 0 || mountedPoints()[newMP] {
		t.Fatalf("umount: %d\n%s", code, out)
	}
}

func TestRenameFATUnmountsAndLabelLine(t *testing.T) {
	allowTmpMounts(t)
	dir := setup(t, "")
	loop := loopDisk(t, dir, "vfat", "STICK")
	if !have("fatlabel") {
		t.Skip("fatlabel not installed")
	}
	mp := filepath.Join(dir, "usb")
	os.MkdirAll(mp, 0o755)
	fst := os.Getenv("FSTABCTL_FSTAB")
	t.Cleanup(func() { exec.Command("umount", mp).Run() })

	// mounted FAT: unmount, rename, mount again
	os.WriteFile(fst, []byte(loop+" "+mp+" vfat defaults,nofail 0 0\n"), 0o644)
	if code, out := runOp(t, true, "mount", mp); code == 0 {
		code, out := runOp(t, false, "rename", mp, "--label", "backup")
		if code != 0 || !strings.Contains(out, "Unmount it") || !strings.Contains(out, "Mount it again") {
			t.Fatalf("preview: %d\n%s", code, out)
		}
		exec.Command("umount", mp).Run()
	} else if !strings.Contains(out, "unknown filesystem") {
		t.Fatalf("mount: %s", out)
	}
	code, out := runOp(t, true, "rename", loop, "--label", "backup")
	if code != 0 || readLabel(loop) != "BACKUP" || !strings.Contains(out, "upper case") {
		t.Fatalf("fat label: %d %q\n%s", code, readLabel(loop), out)
	}

	// an fstab line that finds the drive by name follows the new name
	byLabel := "/dev/disk/by-label/BACKUP"
	if !lexists(byLabel) {
		os.MkdirAll("/dev/disk/by-label", 0o755)
		if os.Symlink(loop, byLabel) != nil {
			t.Skip("can't make /dev/disk/by-label here")
		}
		t.Cleanup(func() { os.Remove(byLabel) })
	}
	os.WriteFile(fst, []byte("LABEL=BACKUP "+mp+" vfat defaults,nofail 0 0\n"), 0o644)
	js := os.Getenv("FSTABCTL_LSBLK_JSON")
	b, _ := os.ReadFile(js)
	os.WriteFile(js, []byte(strings.Replace(string(b), `"STICK"`, `"BACKUP"`, 1)), 0o644)
	code, out = runOp(t, true, "rename", "1", "--label", "PHOTOS")
	if code != 0 || readLabel(loop) != "PHOTOS" {
		t.Fatalf("rename by LABEL line: %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(fst); !strings.Contains(string(b), "LABEL=PHOTOS") {
		t.Fatalf("fstab not updated: %s\n%s", b, out)
	}
}

func TestRenameAndUnmountRefusals(t *testing.T) {
	setup(t, "")
	fst := os.Getenv("FSTABCTL_FSTAB")
	os.WriteFile(fst, []byte("UUID=1 / ext4 defaults 0 1\nUUID=2 /mnt/a ext4 defaults 0 2\nUUID=3 /mnt/b ext4 defaults 0 2\nserver:/x /mnt/nfs nfs defaults 0 0\n"), 0o644)
	cases := [][]string{
		{"umount", "/"},
		{"umount", "/mnt/nowhere"},
		{"rename", "/mnt/a"},
		{"rename", "/mnt/a", "--mountpoint", "/mnt/b"},
		{"rename", "/mnt/a", "--mountpoint", "/etc/data"},
		{"rename", "/mnt/a", "--mountpoint", "relative"},
		{"rename", "/mnt/a", "--mountpoint", "/mnt/a/inside"},
		{"rename", "/", "--mountpoint", "/mnt/root"},
		{"rename", "/mnt/nfs", "--label", "x"},
	}
	for _, c := range cases {
		if code, out := runOp(t, false, c...); code == 0 {
			t.Errorf("%v should be refused\n%s", c, out)
		}
	}
	if _, err := validLabel("a/b", labelTools["ext4"], "ext4"); err == nil {
		t.Error("slash in a label")
	}
	if l, _ := validLabel("data", labelTools["vfat"], "vfat"); l != "DATA" {
		t.Error("FAT labels are upper case")
	}
}
