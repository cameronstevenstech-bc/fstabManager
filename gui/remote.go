package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---- what's a network drive ------------------------------------------------

var remoteKinds = map[string]string{"nfs": "NFS", "nfs4": "NFS", "fuse.sshfs": "SSHFS", "sshfs": "SSHFS",
	"davfs": "WebDAV", "cifs": "SMB", "smb3": "SMB"}

type RemoteDrive struct {
	Entry     int    `json:"entry"`
	Spec      string `json:"spec"`
	Mount     string `json:"mount"`
	Kind      string `json:"kind"`
	Host      string `json:"host"`
	Enabled   bool   `json:"enabled"`
	Mounted   bool   `json:"mounted"`
	OnDemand  bool   `json:"on_demand"` // mounts when first opened
	ReadOnly  bool   `json:"readonly"`
	Options   string `json:"options"`
	Supported bool   `json:"supported"` // added and managed by the Network drives tab
}

func remoteHost(kind, spec string) string {
	switch kind {
	case "WebDAV":
		if u, err := url.Parse(spec); err == nil {
			return u.Hostname()
		}
	case "SMB":
		s := strings.TrimLeft(spec, "/")
		return strings.SplitN(s, "/", 2)[0]
	}
	h := strings.SplitN(spec, ":", 2)[0]
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	return strings.Trim(h, "[]")
}

func remoteState(ents []IdxEntry) []RemoteDrive {
	out := []RemoteDrive{}
	m, trap := mountedPoints(), autofsOnlyPoints() // an automount trap alone isn't "mounted"
	for i, ie := range ents {
		e := ie.E
		kind, ok := remoteKinds[e.Fstype]
		if !ok {
			continue
		}
		out = append(out, RemoteDrive{Entry: i + 1, Spec: e.Spec, Mount: e.File, Kind: kind, Host: remoteHost(kind, e.Spec),
			Enabled: e.Enabled, Mounted: m[e.File] && !trap[e.File], OnDemand: e.HasOpt("x-systemd.automount"), ReadOnly: e.HasOpt("ro"),
			Options: e.Options, Supported: kind != "SMB"})
	}
	return out
}

// ---- checks ------------------------------------------------------------------

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$|^\[?[0-9A-Fa-f:]+\]?$|^[0-9.]+$`)

func validHost(h string) error {
	if h == "" || !hostRe.MatchString(h) || strings.HasPrefix(h, "-") {
		return fail("'%s' isn't a computer name or address", h)
	}
	return nil
}

// reachable tries a TCP connection; "" means it answered.
func reachable(host string, port int) string {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)), 4*time.Second)
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "no such host"):
			return fmt.Sprintf("%s isn't known on your network (check the name, or use its IP address)", host)
		case strings.Contains(msg, "refused"):
			return fmt.Sprintf("%s answered, but nothing is listening on port %d", host, port)
		case strings.Contains(msg, "timeout"):
			return fmt.Sprintf("%s didn't answer on port %d (is it on, and on this network?)", host, port)
		}
		return fmt.Sprintf("couldn't reach %s on port %d: %s", host, port, msg)
	}
	c.Close()
	return ""
}

func needTool(tool, debPkg, rpmPkg string) error {
	if have(tool) || lexists("/sbin/"+tool) || lexists("/usr/sbin/"+tool) {
		return nil
	}
	return fail("this needs %s; install it with: sudo apt install %s (Fedora: sudo dnf install %s)", tool, debPkg, rpmPkg)
}

func remoteOptions(onDemand, ro bool, extra ...string) []string {
	opts := []string{"_netdev", "nofail"}
	if onDemand {
		opts = append(opts, "noauto", "x-systemd.automount", "x-systemd.idle-timeout=600")
	}
	opts = append(opts, "x-systemd.mount-timeout=30")
	if ro {
		opts = append(opts, "ro")
	}
	return append(opts, extra...)
}

// ---- the remote command ----------------------------------------------------------

func (c *Ctx) cmdRemote(args []string) error {
	if len(args) == 0 {
		return fail("remote needs an action: list, add, remove, exports or check-ssh")
	}
	rest := args[1:]
	switch args[0] {
	case "list":
		return c.remoteList()
	case "add":
		if len(rest) == 0 {
			return fail("remote add needs a kind: nfs, sshfs or webdav")
		}
		switch rest[0] {
		case "nfs":
			return c.remoteAddNFS(rest[1:])
		case "sshfs", "ssh":
			return c.remoteAddSSHFS(rest[1:])
		case "webdav", "davfs":
			return c.remoteAddWebDAV(rest[1:])
		case "smb", "cifs":
			return fail("SMB shares aren't supported by this command yet; use Add mount… with the cifs preset")
		}
		return fail("unknown kind '%s'; use nfs, sshfs or webdav", rest[0])
	case "remove":
		return c.remoteRemove(rest)
	case "exports":
		return c.remoteExports(rest)
	case "check-ssh":
		return c.remoteCheckSSH(rest)
	case "ssh-key":
		return c.remoteSSHKey(rest)
	}
	return fail("unknown remote action '%s'", args[0])
}

func (c *Ctx) remoteList() error {
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	list := remoteState(fs.Entries())
	if len(list) == 0 {
		c.pl("No network drives in fstab.")
		return nil
	}
	var rows [][]string
	for _, r := range list {
		st := "not mounted"
		switch {
		case !r.Enabled:
			st = "disabled"
		case r.Mounted:
			st = "mounted"
		case r.OnDemand:
			st = "mounts when opened"
		}
		rows = append(rows, []string{strconv.Itoa(r.Entry), r.Kind, r.Spec, r.Mount, st})
	}
	c.pl(table([]string{"#", "Kind", "Share", "Mount point", "State"}, rows, false))
	return nil
}

func defaultRemoteMount(host, path string) string {
	n := filepath.Base(strings.TrimRight(path, "/"))
	if n == "" || n == "/" || n == "." {
		n = strings.SplitN(host, ".", 2)[0]
	}
	n = regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(n, "-")
	return "/mnt/" + strings.Trim(n, "-")
}

// addRemoteEntry previews or writes a network fstab line, then (if asked) mounts it.
func (c *Ctx) addRemoteEntry(fs *Fstab, e *Entry, note string, before func() error) error {
	c.pending = map[string]bool{e.File: true}
	fs.Append(e)
	if !c.apply {
		return c.writeFstab(fs.Text(), note, nil)
	}
	if err := needRoot("adding a network drive"); err != nil {
		return err
	}
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}
	c.quietNext, c.partialUndo = true, true
	if err := c.writeFstab(fs.Text(), note, nil); err != nil {
		return err
	}
	os.MkdirAll(e.File, 0o755)
	if have("systemctl") && isDir("/run/systemd/system") && fstabPath() == "/etc/fstab" {
		runCmd("systemctl", "daemon-reload")
		if e.HasOpt("x-systemd.automount") {
			unit, _, _ := runCmd("systemd-escape", "--path", "--suffix=automount", e.File)
			if u := strings.TrimSpace(unit); u != "" {
				runCmd("systemctl", "restart", u)
				c.pf("✓ %s mounts when you first open it\n", e.File)
				return nil
			}
		}
	}
	if err := c.doMount(e.File); err != nil {
		return fail("added to fstab, but mounting failed: %v. It will be tried again at the next startup; "+
			"Mount now on the Mounts tab retries", err)
	}
	c.pf("✓ mounted at %s\n", e.File)
	return nil
}

func checkRemoteMount(mp string, fs *Fstab) error {
	return checkNewMountPoint(mp, "", fs.Entries())
}

// ---- NFS -------------------------------------------------------------------------

func (c *Ctx) remoteAddNFS(args []string) error {
	a, err := parseArgs(args, "mountpoint=", "version=", "readonly", "at-startup")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 || !strings.Contains(a.pos[0], ":/") {
		return fail("usage: remote add nfs SERVER:/EXPORT [--mountpoint DIR] [--version 3|4] [--readonly] [--at-startup]")
	}
	parts := strings.SplitN(a.pos[0], ":", 2)
	host, export := parts[0], parts[1]
	if err := validHost(host); err != nil {
		return err
	}
	if err := needTool("mount.nfs", "nfs-common", "nfs-utils"); err != nil {
		return err
	}
	ver := a.str("version")
	extra := []string{}
	switch ver {
	case "", "auto":
	case "3", "4", "4.1", "4.2":
		extra = append(extra, "vers="+ver)
	default:
		return fail("--version must be 3, 4, 4.1 or 4.2")
	}
	mp := a.str("mountpoint")
	if mp == "" {
		mp = defaultRemoteMount(host, export)
	}
	mp = filepath.Clean(mp)
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	if err := checkRemoteMount(mp, fs); err != nil {
		return err
	}
	for _, ie := range fs.Entries() {
		if ie.E.Spec == a.pos[0] && ie.E.Enabled {
			return fail("%s is already in fstab (at %s)", a.pos[0], ie.E.File)
		}
	}
	onDemand := !a.has("at-startup")
	c.pf("Will add the NFS share %s at %s", a.pos[0], mp)
	if onDemand {
		c.pl(". It mounts when you first open the folder, so a missing server never slows startup.")
	} else {
		c.pl(". It mounts at startup, once the network is up; startup carries on if the server is away.")
	}
	if msg := reachable(host, 2049); msg != "" {
		c.pl("Warning: " + msg + ". You can add it anyway; it mounts when the server is back.")
	} else {
		c.pf("✓ %s answers on the NFS port\n", host)
	}
	c.pl("")
	e := &Entry{Spec: a.pos[0], File: mp, Fstype: "nfs", Options: strings.Join(remoteOptions(onDemand, a.has("readonly"), extra...), ","), Enabled: true}
	return c.addRemoteEntry(fs, e, "remote add nfs "+a.pos[0], nil)
}

func (c *Ctx) remoteExports(args []string) error {
	if len(args) != 1 {
		return fail("usage: remote exports SERVER")
	}
	if err := validHost(args[0]); err != nil {
		return err
	}
	if err := needTool("showmount", "nfs-common", "nfs-utils"); err != nil {
		return err
	}
	o, er, code := runCmd("showmount", "-e", "--no-headers", args[0])
	if code != 0 {
		return fail("couldn't list shares on %s: %s. NFSv4-only servers don't list them; type the folder instead",
			args[0], strings.TrimSpace(er))
	}
	for _, l := range strings.Split(strings.TrimSpace(o), "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			c.pl(f[0])
		}
	}
	return nil
}

// ---- SSHFS ------------------------------------------------------------------------

const sshKeyName = "fstab-manager_ed25519"

type sshTarget struct {
	User, Host, Path string
	Port             int
	Key, KnownHosts  string
}

func parseSSHSpec(s string, port int) (sshTarget, error) {
	t := sshTarget{Port: port}
	i := strings.Index(s, ":")
	if i < 0 {
		return t, fail("write it as user@computer:/folder")
	}
	t.Host, t.Path = s[:i], s[i+1:]
	if j := strings.LastIndex(t.Host, "@"); j >= 0 {
		t.User, t.Host = t.Host[:j], t.Host[j+1:]
	}
	if t.User == "" {
		t.User = realUser().Username
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*$`).MatchString(t.User) {
		return t, fail("'%s' isn't a user name", t.User)
	}
	if err := validHost(t.Host); err != nil {
		return t, err
	}
	if t.Path == "" {
		t.Path = "/home/" + t.User
	}
	if !strings.HasPrefix(t.Path, "/") {
		return t, fail("the folder on the other computer must start with / (for example /home/%s)", t.User)
	}
	home := homeDir()
	t.Key = filepath.Join(home, ".ssh", sshKeyName)
	t.KnownHosts = filepath.Join(home, ".ssh", "known_hosts")
	return t, nil
}

func (t sshTarget) spec() string { return t.User + "@" + t.Host + ":" + t.Path }

func (t sshTarget) hostKeyName() string {
	if t.Port == 22 {
		return t.Host
	}
	return fmt.Sprintf("[%s]:%d", t.Host, t.Port)
}

func (t sshTarget) known() bool {
	_, _, code := runCmd("ssh-keygen", "-F", t.hostKeyName(), "-f", t.KnownHosts)
	return code == 0
}

func (t sshTarget) fingerprints() []string {
	o, _, _ := runCmd("ssh-keyscan", "-T", "5", "-p", strconv.Itoa(t.Port), t.Host)
	if strings.TrimSpace(o) == "" {
		return nil
	}
	cmd := exec.Command("ssh-keygen", "-lf", "-")
	cmd.Stdin = strings.NewReader(o)
	out, _ := cmd.Output()
	var fps []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if f := strings.Fields(l); len(f) >= 4 {
			fps = append(fps, f[1]+" "+strings.Trim(f[len(f)-1], "()"))
		}
	}
	return fps
}

func (t sshTarget) keyLoginWorks() bool {
	if !pathExists(t.Key) {
		return false
	}
	_, _, code := runCmd("ssh", "-i", t.Key, "-p", strconv.Itoa(t.Port), "-o", "BatchMode=yes", "-o", "ConnectTimeout=6",
		"-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+t.KnownHosts,
		t.User+"@"+t.Host, "true")
	return code == 0
}

func (c *Ctx) remoteCheckSSH(args []string) error {
	a, err := parseArgs(args, "port=")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: remote check-ssh USER@COMPUTER:/FOLDER [--port N]")
	}
	port, err := a.intOr("port", 22)
	if err != nil {
		return err
	}
	t, err := parseSSHSpec(a.pos[0], port)
	if err != nil {
		return err
	}
	if msg := reachable(t.Host, t.Port); msg != "" {
		return fail("%s", msg)
	}
	c.pf("✓ %s answers on port %d\n", t.Host, t.Port)
	if t.known() {
		c.pl("✓ this computer already trusts it (it's in your known_hosts)")
	} else {
		c.pl("This computer hasn't connected to it before. Its fingerprints (compare them with the other computer's if you can):")
		for _, f := range t.fingerprints() {
			c.pl("  " + f)
		}
	}
	if t.keyLoginWorks() {
		c.pl("✓ key login works; it's ready to add")
		return nil
	}
	return &exitErr{3, "key login isn't set up yet: use “Set up key login” (or 'fstabctl remote ssh-key " + t.User + "@" + t.Host + "')"}
}

// SetupSSHKey makes fstab Manager's key (no passphrase, so the system can mount at startup) and installs it on the
// other computer with ssh-copy-id, answering its password prompt. Runs as you, not root.
func SetupSSHKey(spec string, port int, password, tmpdir string) (string, error) {
	t, err := parseSSHSpec(spec, port)
	if err != nil {
		return "", err
	}
	var log strings.Builder
	sshDir := filepath.Dir(t.Key)
	os.MkdirAll(sshDir, 0o700)
	if !pathExists(t.Key) {
		host, _ := os.Hostname()
		if _, er, code := runCmd("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "fstab Manager on "+host, "-f", t.Key); code != 0 {
			return "", fmt.Errorf("ssh-keygen: %s", strings.TrimSpace(er))
		}
		log.WriteString("✓ made a key for fstab Manager: " + t.Key + "\n")
	}
	if t.keyLoginWorks() {
		log.WriteString("✓ key login already works\n")
		return log.String(), nil
	}
	if password == "" {
		return log.String(), fmt.Errorf("enter your password on %s, once, to install the key", t.Host)
	}
	askpass := filepath.Join(tmpdir, "askpass.sh")
	if err := os.WriteFile(askpass, []byte("#!/bin/sh\nprintf '%s\\n' \"$FSTAB_MANAGER_PW\"\n"), 0o700); err != nil {
		return "", err
	}
	defer os.Remove(askpass)
	cmd := exec.Command("ssh-copy-id", "-i", t.Key+".pub", "-p", strconv.Itoa(t.Port),
		"-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile="+t.KnownHosts,
		"-o", "PreferredAuthentications=password,keyboard-interactive", "-o", "NumberOfPasswordPrompts=1",
		t.User+"@"+t.Host)
	cmd.Env = append(os.Environ(), "SSH_ASKPASS="+askpass, "SSH_ASKPASS_REQUIRE=force", "FSTAB_MANAGER_PW="+password,
		"DISPLAY="+firstNonEmpty(os.Getenv("DISPLAY"), ":0"))
	cmd.Stdin = nil
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	if !t.keyLoginWorks() {
		msg := strings.TrimSpace(out.String())
		if strings.Contains(msg, "Permission denied") {
			msg = "the password wasn't accepted"
		} else if runErr != nil && msg == "" {
			msg = runErr.Error()
		}
		return log.String(), fmt.Errorf("couldn't install the key: %s", lastLine(msg))
	}
	log.WriteString("✓ installed the key on " + t.Host + "; key login works now\n")
	return log.String(), nil
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimPrefix(strings.TrimSpace(l[len(l)-1]), "/usr/bin/ssh-copy-id: ")
}

func (c *Ctx) remoteAddSSHFS(args []string) error {
	a, err := parseArgs(args, "mountpoint=", "port=", "readonly", "at-startup")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: remote add sshfs USER@COMPUTER:/FOLDER [--mountpoint DIR] [--port N] [--readonly] [--at-startup]")
	}
	port, err := a.intOr("port", 22)
	if err != nil {
		return err
	}
	t, err := parseSSHSpec(a.pos[0], port)
	if err != nil {
		return err
	}
	if err := needTool("sshfs", "sshfs", "fuse-sshfs"); err != nil {
		return err
	}
	mp := a.str("mountpoint")
	if mp == "" {
		mp = defaultRemoteMount(t.Host, t.Path)
	}
	mp = filepath.Clean(mp)
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	if err := checkRemoteMount(mp, fs); err != nil {
		return err
	}
	_, uid, gid, err := userIDs()
	if err != nil {
		return err
	}
	onDemand := !a.has("at-startup")
	c.pf("Will add %s's folder %s at %s, signing in as %s with fstab Manager's key (%s)", t.Host, t.Path, mp, t.User, t.Key)
	if onDemand {
		c.pl(". It mounts when you first open the folder.")
	} else {
		c.pl(". It mounts at startup, once the network is up.")
	}
	ready := true
	if msg := reachable(t.Host, t.Port); msg != "" {
		c.pl("Warning: " + msg + ".")
	} else if !t.known() || !t.keyLoginWorks() {
		ready = false
		c.pl("Key login to " + t.Host + " isn't set up yet. Set it up first (“Set up key login”, or 'fstabctl remote ssh-key " +
			t.User + "@" + t.Host + "'), so the system can sign in without a password.")
	} else {
		c.pf("✓ key login to %s works\n", t.Host)
	}
	c.pl("Files there appear as yours. The key stays in your .ssh folder; the system reads it to sign in.")
	c.pl("")
	extra := []string{"reconnect", "ServerAliveInterval=15", "ServerAliveCountMax=3", "allow_other", "default_permissions",
		fmt.Sprintf("uid=%d", uid), fmt.Sprintf("gid=%d", gid), "IdentityFile=" + t.Key, "UserKnownHostsFile=" + t.KnownHosts,
		"StrictHostKeyChecking=yes", "BatchMode=yes"}
	if t.Port != 22 {
		extra = append(extra, "port="+strconv.Itoa(t.Port))
	}
	// sshfs rejects "nofail"; it isn't needed: a network drive that fails never stops startup, and on-demand drives
	// aren't mounted at startup at all.
	var opts []string
	for _, o := range remoteOptions(onDemand, a.has("readonly"), extra...) {
		if o != "nofail" {
			opts = append(opts, o)
		}
	}
	e := &Entry{Spec: t.spec(), File: mp, Fstype: "fuse.sshfs", Options: strings.Join(opts, ","), Enabled: true}
	if c.apply && !ready {
		return fail("set up key login to %s first", t.Host)
	}
	return c.addRemoteEntry(fs, e, "remote add sshfs "+t.spec(), func() error {
		if !t.keyLoginWorks() { // as root, with your key and known_hosts: exactly what the mount will do
			return fail("signing in to %s with %s didn't work; set up key login again", t.Host, t.Key)
		}
		return nil
	})
}

// ---- WebDAV ------------------------------------------------------------------------

var davSecrets = "/etc/davfs2/secrets"

func davQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// davCheck asks the server for the folder (PROPFIND), to catch a wrong address or password before anything is saved.
func davCheck(u, user, pass string) error {
	req, err := http.NewRequest("PROPFIND", u, strings.NewReader(`<?xml version="1.0"?><propfind xmlns="DAV:"><prop><resourcetype/></prop></propfind>`))
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml")
	req.SetBasicAuth(user, pass)
	cl := &http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{}}}
	resp, err := cl.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "certificate") {
			return fail("the server's certificate isn't trusted: %v", err)
		}
		return fail("couldn't reach %s: %v", u, err)
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode == 207 || resp.StatusCode == 200:
		return nil
	case resp.StatusCode == 401:
		return fail("the server refused the user name or password")
	case resp.StatusCode == 404:
		return fail("there's no WebDAV folder at that address (for Nextcloud it's https://SERVER/remote.php/dav/files/USER/)")
	case resp.StatusCode == 405:
		return fail("that address isn't a WebDAV folder")
	}
	return fail("the server answered %s", resp.Status)
}

func (c *Ctx) remoteAddWebDAV(args []string) error {
	a, err := parseArgs(args, "mountpoint=", "username=", "password-file=", "readonly", "at-startup", "no-check")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 || !a.has("username") {
		return fail("usage: remote add webdav https://SERVER/PATH --username NAME --password-file FILE [--mountpoint DIR] [--readonly] [--at-startup]")
	}
	u, err := url.Parse(a.pos[0])
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fail("give the full address, starting with https://")
	}
	if strings.ContainsAny(a.pos[0], " \t\"") {
		return fail("the address can't contain spaces or quotes; use %%20 for a space")
	}
	user := a.str("username")
	if user == "" || strings.ContainsAny(user, "\n\t\"") {
		return fail("give your user name")
	}
	pass := ""
	if pf := a.str("password-file"); pf != "" {
		b, err := os.ReadFile(pf)
		if err != nil {
			return fail("couldn't read the password: %v", err)
		}
		pass = strings.TrimRight(string(b), "\r\n")
	}
	if strings.ContainsAny(pass, "\n") {
		return fail("the password can't contain a line break")
	}
	if err := needTool("mount.davfs", "davfs2", "davfs2"); err != nil {
		return err
	}
	mp := a.str("mountpoint")
	if mp == "" {
		mp = defaultRemoteMount(u.Hostname(), "")
	}
	mp = filepath.Clean(mp)
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	if err := checkRemoteMount(mp, fs); err != nil {
		return err
	}
	for _, ie := range fs.Entries() {
		if ie.E.Spec == a.pos[0] && ie.E.Enabled {
			return fail("%s is already in fstab (at %s)", a.pos[0], ie.E.File)
		}
	}
	_, uid, gid, err := userIDs()
	if err != nil {
		return err
	}
	onDemand := !a.has("at-startup")
	c.pf("Will add the WebDAV folder %s at %s, signing in as %s", a.pos[0], mp, user)
	if onDemand {
		c.pl(". It mounts when you first open the folder.")
	} else {
		c.pl(". It mounts at startup, once the network is up.")
	}
	if u.Scheme == "http" {
		c.pl("Warning: this address isn't encrypted (http); your password and files cross the network readable. Use https if the server offers it.")
	}
	if !a.has("no-check") {
		if pass == "" {
			return fail("give the password (--password-file), so the server can be checked")
		}
		if err := davCheck(a.pos[0], user, pass); err != nil {
			return err
		}
		c.pf("✓ %s accepted the user name and password\n", u.Hostname())
	}
	c.pf("The password is saved in %s, which only the administrator can read.\n\n", davSecrets)
	extra := []string{fmt.Sprintf("uid=%d", uid), fmt.Sprintf("gid=%d", gid), "file_mode=0644", "dir_mode=0755"}
	e := &Entry{Spec: a.pos[0], File: mp, Fstype: "davfs", Options: strings.Join(remoteOptions(onDemand, a.has("readonly"), extra...), ","), Enabled: true}
	return c.addRemoteEntry(fs, e, "remote add webdav "+a.pos[0], func() error {
		if pf := a.str("password-file"); pf != "" {
			defer os.Remove(pf)
		}
		return setDavSecret(a.pos[0], user, pass)
	})
}

// setDavSecret writes (or replaces) the secrets line for url; "" user removes it.
func setDavSecret(u, user, pass string) error {
	var keep []string
	if b, err := os.ReadFile(davSecrets); err == nil {
		for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			f := strings.Fields(l)
			if len(f) > 0 && (f[0] == u || f[0] == escape(u)) {
				continue
			}
			keep = append(keep, l)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if user != "" {
		keep = append(keep, escape(u)+" "+davQuote(user)+" "+davQuote(pass))
	}
	os.MkdirAll(filepath.Dir(davSecrets), 0o755)
	tmp := davSecrets + ".fstabctl-tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(keep, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, davSecrets)
}

// remoteRemove unmounts a network drive, takes it out of fstab, and forgets a WebDAV password.
func (c *Ctx) remoteRemove(args []string) error {
	a, err := parseArgs(args, "expect=")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: remote remove TARGET   (mount point or # from 'remote list')")
	}
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	ie, err := findExpected(fs, a)
	if err != nil {
		return err
	}
	kind, ok := remoteKinds[ie.E.Fstype]
	if !ok {
		return fail("%s isn't a network drive", nameOf(ie.E))
	}
	mounted := mountedPoints()[ie.E.File]
	c.pf("Will remove the %s drive %s (%s):\n", kind, ie.E.File, ie.E.Spec)
	step := 1
	if mounted {
		c.pf("  %d. Unmount it\n", step)
		step++
	}
	c.pf("  %d. Take it out of fstab\n", step)
	step++
	if kind == "WebDAV" {
		c.pf("  %d. Delete its saved password from %s\n", step, davSecrets)
	}
	if kind == "SSHFS" {
		c.pl("fstab Manager's SSH key stays in your .ssh folder, in case other drives use it.")
	}
	c.pl("Nothing on the server is touched.\n")
	spec := ie.E.Spec
	fs.Remove(ie.Idx)
	if !c.apply {
		return c.writeFstab(fs.Text(), "remote remove "+spec, nil)
	}
	if err := needRoot("removing a network drive"); err != nil {
		return err
	}
	if mounted {
		if err := doUnmount(ie.E.File); err != nil {
			return err
		}
		c.pf("✓ unmounted %s\n", ie.E.File)
	}
	c.quietNext, c.partialUndo = true, true
	if err := c.writeFstab(fs.Text(), "remote remove "+spec, nil); err != nil {
		return err
	}
	if kind == "WebDAV" {
		if err := setDavSecret(spec, "", ""); err == nil {
			c.pl("✓ forgot the saved password")
		}
	}
	if isEmptyDir(ie.E.File) && !mountedPoints()[ie.E.File] {
		os.Remove(ie.E.File)
	}
	return nil
}

// remoteSSHKey: the command-line way to SetupSSHKey. Run it as yourself (not with sudo): the key is yours.
func (c *Ctx) remoteSSHKey(args []string) error {
	a, err := parseArgs(args, "port=", "password-file=")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: remote ssh-key USER@COMPUTER [--port N] --password-file FILE")
	}
	if os.Geteuid() == 0 && invoker() != "" {
		return fail("run this as yourself, not with sudo: the key belongs to you")
	}
	port, err := a.intOr("port", 22)
	if err != nil {
		return err
	}
	spec := a.pos[0]
	if !strings.Contains(spec, ":") {
		spec += ":/"
	}
	pw := ""
	if pf := a.str("password-file"); pf != "" {
		b, err := os.ReadFile(pf)
		if err != nil {
			return fail("couldn't read the password: %v", err)
		}
		pw = strings.TrimRight(string(b), "\r\n")
	}
	if !c.apply {
		c.pf("Will make fstab Manager's SSH key (if needed) and install it on %s, signing in with your password once.\n", spec)
		c.pl("\n(dry run: nothing changed)")
		return nil
	}
	out, err := SetupSSHKey(spec, port, pw, os.TempDir())
	c.w.Write([]byte(out))
	if err != nil {
		return fail("%v", err)
	}
	return nil
}
