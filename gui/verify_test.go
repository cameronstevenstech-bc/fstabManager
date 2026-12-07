package main

import (
	"regexp"
	"strings"
	"testing"
)

// "Check before restart" must say no when a missing disk without nofail would stop startup.
func TestVerifyStopsOnBootBlocker(t *testing.T) {
	setup(t, "UUID=gone-1234 /mnt/a ext4 defaults 0 2\n")
	code, out := op(t, false, "verify")
	if code != 1 || !strings.Contains(out, "Don't restart yet") || !strings.Contains(out, "✗ /mnt/a") {
		t.Fatalf("expected a blocking verdict (code 1), got %d:\n%s", code, out)
	}
}

// With nofail the same missing disk no longer blocks startup.
func TestVerifyAllowsNofail(t *testing.T) {
	setup(t, "UUID=gone-1234 /mnt/a ext4 defaults,nofail 0 2\n")
	code, out := op(t, false, "verify")
	if code != 0 || strings.Contains(out, "Don't restart yet") {
		t.Fatalf("nofail entry should not block restart, got %d:\n%s", code, out)
	}
}

// Plain fstab changes end with the backup to restore, in the form the window's Undo button looks for.
func TestChangeOffersUndo(t *testing.T) {
	setup(t, "UUID=a /mnt/a ext4 defaults,nofail 0 2\n")
	code, out := op(t, true, "set", "1", "--expect", "UUID=a", "--add-options", "noatime")
	if code != 0 {
		t.Fatalf("set failed: %s", out)
	}
	m := regexp.MustCompile(`restore backup (\S+) \(Undo`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no Undo hint in output:\n%s", out)
	}
	if code, out := op(t, true, "restore", m[1]); code != 0 || strings.Contains(readF(t), "noatime") {
		t.Fatalf("undo didn't restore the old fstab (code %d):\n%s\n%s", code, out, readF(t))
	}
}

// An automount that hasn't been opened shows only its autofs trap; once opened, the real filesystem appears too.
func TestAutofsOnly(t *testing.T) {
	m := autofsOnlyIn("systemd-1 /mnt/usb autofs rw 0 0\n" +
		"systemd-1 /mnt/nas autofs rw 0 0\n/dev/sdc1 /mnt/nas ext4 rw 0 0\n" +
		"/dev/sda1 /storage ext4 rw 0 0\nsystemd-1 /mnt/my\\040disk autofs rw 0 0\n")
	if !m["/mnt/usb"] || m["/mnt/nas"] || m["/storage"] || !m["/mnt/my disk"] {
		t.Fatalf("autofsOnlyIn = %v", m)
	}
}
