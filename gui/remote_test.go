package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These use a local SSH server on 127.0.0.1:2222 (user camtest, password in FM_TEST_SSH_PW) and a WebDAV server at
// FM_TEST_DAV_URL (user davuser, password in FM_TEST_DAV_PW). Without them, they're skipped.

func remoteSetup(t *testing.T) string {
	t.Helper()
	allowTmpMounts(t)
	dir := setup(t, "")
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0o755)
	t.Setenv("FSTABCTL_HOME", home)
	return dir
}

func TestRemoteSSHFS(t *testing.T) {
	pw := os.Getenv("FM_TEST_SSH_PW")
	if pw == "" || os.Geteuid() != 0 || !have("sshfs") || reachable("127.0.0.1", 2222) != "" {
		t.Skip("needs root, sshfs and a test SSH server on 127.0.0.1:2222")
	}
	dir := remoteSetup(t)
	spec := "camtest@127.0.0.1:/home/camtest"
	mp := filepath.Join(dir, "ssh")
	t.Cleanup(func() { exec.Command("umount", mp).Run() })

	code, out := runOp(t, false, "remote", "add", "sshfs", spec, "--port", "2222", "--mountpoint", mp)
	if code != 0 || !strings.Contains(out, "isn't set up yet") {
		t.Fatalf("preview before key: %d\n%s", code, out)
	}
	if code, _ := runOp(t, true, "remote", "add", "sshfs", spec, "--port", "2222", "--mountpoint", mp); code == 0 {
		t.Fatal("adding without key login should be refused")
	}
	if _, err := SetupSSHKey(spec, 2222, "wrong-password", dir); err == nil || !strings.Contains(err.Error(), "wasn't accepted") {
		t.Fatalf("wrong password: %v", err)
	}
	log, err := SetupSSHKey(spec, 2222, pw, dir)
	if err != nil || !strings.Contains(log, "key login works") {
		t.Fatalf("key setup: %v\n%s", err, log)
	}
	if code, out := runOp(t, false, "remote", "check-ssh", spec, "--port", "2222"); code != 0 || !strings.Contains(out, "ready to add") {
		t.Fatalf("check: %d\n%s", code, out)
	}
	code, out = runOp(t, true, "remote", "add", "sshfs", spec, "--port", "2222", "--mountpoint", mp)
	if code != 0 || !mountedPoints()[mp] {
		t.Fatalf("add: %d\n%s", code, out)
	}
	b, _ := os.ReadFile(os.Getenv("FSTABCTL_FSTAB"))
	if !strings.Contains(string(b), "fuse.sshfs") || strings.Contains(string(b), "nofail") || !strings.Contains(string(b), "port=2222") {
		t.Fatalf("fstab: %s", b)
	}
	if code, out := runOp(t, true, "remote", "remove", mp); code != 0 || mountedPoints()[mp] {
		t.Fatalf("remove: %d\n%s", code, out)
	}
}

func TestRemoteWebDAV(t *testing.T) {
	u, pw := os.Getenv("FM_TEST_DAV_URL"), os.Getenv("FM_TEST_DAV_PW")
	if u == "" || os.Geteuid() != 0 || !have("mount.davfs") {
		t.Skip("needs root, davfs2 and a test WebDAV server")
	}
	dir := remoteSetup(t)
	old := davSecrets
	davSecrets = filepath.Join(dir, "secrets")
	t.Cleanup(func() { davSecrets = old })
	pf := filepath.Join(dir, "pw")
	os.WriteFile(pf, []byte("wrong"), 0o600)
	mp := filepath.Join(dir, "dav")
	if code, out := runOp(t, false, "remote", "add", "webdav", u, "--username", "davuser", "--password-file", pf, "--mountpoint", mp); code == 0 || !strings.Contains(out, "refused") {
		t.Fatalf("wrong password: %d\n%s", code, out)
	}
	os.WriteFile(pf, []byte(pw), 0o600)
	// the real mount needs the system's secrets file, so only check what's written here
	code, out := runOp(t, true, "remote", "add", "webdav", u, "--username", "davuser", "--password-file", pf, "--mountpoint", mp)
	t.Cleanup(func() { exec.Command("umount", mp).Run() })
	if !strings.Contains(out, "accepted") {
		t.Fatalf("add: %d\n%s", code, out)
	}
	s, _ := os.ReadFile(davSecrets)
	if !strings.Contains(string(s), `"davuser"`) || !strings.Contains(string(s), davQuote(pw)) {
		t.Fatalf("secrets: %s", s)
	}
	if fi, _ := os.Stat(davSecrets); fi.Mode().Perm() != 0o600 {
		t.Errorf("secrets mode %v", fi.Mode().Perm())
	}
	if lexists(pf) {
		t.Error("the password file should be deleted after use")
	}
	exec.Command("umount", mp).Run()
	if code, out := runOp(t, true, "remote", "remove", mp); code != 0 {
		t.Fatalf("remove: %d\n%s", code, out)
	}
	if s, _ := os.ReadFile(davSecrets); strings.Contains(string(s), "davuser") {
		t.Fatalf("password not forgotten: %s", s)
	}
}

func TestRemoteNFSAndRefusals(t *testing.T) {
	remoteSetup(t)
	if !have("mount.nfs") && !lexists("/sbin/mount.nfs") && !lexists("/usr/sbin/mount.nfs") {
		t.Skip("needs nfs-common")
	}
	code, out := runOp(t, false, "remote", "add", "nfs", "nas.local:/volume1/media", "--version", "4.1", "--mountpoint", "/mnt/media-nfs")
	if code != 0 || !strings.Contains(out, "x-systemd.automount") || !strings.Contains(out, "vers=4.1") || !strings.Contains(out, "_netdev") {
		t.Fatalf("nfs preview: %d\n%s", code, out)
	}
	for _, c := range [][]string{
		{"remote", "add", "nfs", "no-colon"},
		{"remote", "add", "nfs", "bad host:/x"},
		{"remote", "add", "nfs", "nas:/x", "--version", "7"},
		{"remote", "add", "nfs", "nas:/x", "--mountpoint", "relative"},
		{"remote", "add", "sshfs", "user@host:relative"},
		{"remote", "add", "sshfs", "bad user@host:/x"},
		{"remote", "add", "webdav", "ftp://x/", "--username", "u"},
		{"remote", "add", "webdav", "https://x/a b", "--username", "u"},
		{"remote", "add", "webdav", "https://x/"},
		{"remote", "add", "smb", "//nas/share"},
		{"remote", "remove", "/"},
		{"remote", "nonsense"},
	} {
		if code, out := runOp(t, false, c...); code == 0 {
			t.Errorf("%v should be refused\n%s", c, out)
		}
	}
	if remoteHost("WebDAV", "https://cloud.example.com/remote.php/dav/") != "cloud.example.com" ||
		remoteHost("SSHFS", "me@pi.local:/srv") != "pi.local" || remoteHost("NFS", "nas:/x") != "nas" {
		t.Error("remoteHost")
	}
	if davQuote(`a"b\c`) != `"a\"b\\c"` {
		t.Error("davQuote")
	}
}
