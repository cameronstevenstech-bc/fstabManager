package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---- what's using a mount --------------------------------------------------

// mountsUnder lists mount points strictly inside mp.
func mountsUnder(mp string) []string {
	var out []string
	for m := range mountedPoints() {
		if m != mp && strings.HasPrefix(m, strings.TrimRight(mp, "/")+"/") {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

func under(p, mp string) bool {
	mp = strings.TrimRight(mp, "/")
	return p == mp || strings.HasPrefix(p, mp+"/")
}

// procsUsing names the programs with a file, folder or working directory open inside mp.
// Without root only your own programs can be seen; full says whether every process was readable.
func procsUsing(mp string) (out []string, full bool) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	full = true
	self := os.Getpid()
	seen := map[string]bool{}
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid == self {
			continue
		}
		base := filepath.Join("/proc", d.Name())
		hit := false
		for _, l := range []string{"cwd", "exe"} {
			if t, err := os.Readlink(filepath.Join(base, l)); err == nil && under(t, mp) {
				hit = true
			}
		}
		fds, err := os.ReadDir(filepath.Join(base, "fd"))
		if err != nil {
			full = false
		}
		for _, fd := range fds {
			if hit {
				break
			}
			if t, err := os.Readlink(filepath.Join(base, "fd", fd.Name())); err == nil && under(strings.TrimSuffix(t, " (deleted)"), mp) {
				hit = true
			}
		}
		if hit {
			comm, _ := os.ReadFile(filepath.Join(base, "comm"))
			name := strings.TrimSpace(string(comm))
			if name == "" {
				name = "program"
			}
			if s := fmt.Sprintf("%s (process %d)", name, pid); !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out, full
}

func listShort(items []string, max int) string {
	if len(items) <= max {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:max], ", ") + fmt.Sprintf(" and %d more", len(items)-max)
}

// unmountBlockers: reasons mp can't be unmounted now (empty = fine).
func unmountBlockers(mp string) []string {
	var why []string
	if ownProtected[mp] || systemMounts[mp] {
		return []string{mp + " is part of the system; it can't be unmounted while Linux is running"}
	}
	if h := homeDir(); h != "" && under(h, mp) {
		why = append(why, "your home folder ("+h+") is on it")
	}
	if sub := mountsUnder(mp); len(sub) > 0 {
		why = append(why, "other drives are mounted inside it ("+listShort(sub, 4)+"); unmount those first")
	}
	for _, a := range readProcSwaps() {
		if under(realpath(a.name), mp) {
			why = append(why, "the swap file "+a.name+" on it is on; turn it off on the Swap tab first")
		}
	}
	return why
}

// linksInto lists home links (that fstab Manager tracks) pointing inside mp.
func linksInto(mp string) []LinkInfo {
	var out []LinkInfo
	home := homeDir()
	for _, l := range managedLinks(home, currentEntriesQuiet(), mountedPoints()) {
		if l.AbsTarget != "" && under(l.AbsTarget, mp) {
			out = append(out, l)
		}
	}
	return out
}

func doUnmount(mp string) error {
	runCmd("sync")
	o, er, code := runCmd("umount", mp)
	if code == 0 {
		return nil
	}
	msg := strings.TrimSpace(er + " " + o)
	if users, _ := procsUsing(mp); len(users) > 0 {
		return fail("%s is in use by %s. Close those programs (or any file manager window showing it) and try again",
			mp, listShort(users, 5))
	}
	return fail("couldn't unmount %s: %s", mp, msg)
}

func (c *Ctx) doMount(mp string) error {
	if !pathExists(mp) {
		os.MkdirAll(mp, 0o755)
	}
	if have("systemctl") && isDir("/run/systemd/system") && fstabPath() == "/etc/fstab" {
		runCmd("systemctl", "daemon-reload")
	}
	margs := []string{mp}
	if fstabPath() != "/etc/fstab" {
		margs = []string{"--fstab", fstabPath(), mp}
	}
	o, er, code := runCmd("mount", margs...)
	if code != 0 {
		return fmt.Errorf("%s", strings.TrimSpace(er+" "+o))
	}
	return nil
}

// mountTarget finds what to unmount or rename: an fstab entry (# or mount point), or any mounted folder.
func mountTarget(fs *Fstab, a *argset) (mp string, ie *IdxEntry, err error) {
	t := a.pos[0]
	if x, e := findExpected(fs, a); e == nil {
		return x.E.File, &x, nil
	} else if a.str("expect") != "" {
		return "", nil, e
	}
	if p := filepath.Clean(t); strings.HasPrefix(t, "/") && mountedPoints()[p] {
		return p, nil, nil
	}
	return "", nil, fail("nothing mounted at '%s' and no fstab entry matches it", t)
}

// ---- unmount -------------------------------------------------------------------

func (c *Ctx) cmdUmount(args []string) error {
	a, err := parseArgs(args, "expect=")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: umount TARGET   (a mount point, or # from 'list')")
	}
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	mp, ie, err := mountTarget(fs, a)
	if err != nil {
		return err
	}
	if ie != nil && ie.E.Fstype == "swap" {
		return fail("that's swap; turn it off on the Swap tab (or 'fstabctl swap off')")
	}
	if !mountedPoints()[mp] {
		return fail("%s isn't mounted", mp)
	}
	if why := unmountBlockers(mp); len(why) > 0 {
		return fail("can't unmount %s: %s", mp, strings.Join(why, "; "))
	}
	c.pf("Will unmount %s.\n", mp)
	if ie != nil && ie.E.Enabled && !ie.E.HasOpt("noauto") {
		if ie.E.HasOpt("x-systemd.automount") {
			c.pl("It mounts again by itself when something opens the folder, and at the next startup.")
		} else {
			c.pl("It mounts again at the next startup (use Disable to stop that).")
		}
	}
	if links := linksInto(mp); len(links) > 0 {
		var names []string
		for _, l := range links {
			names = append(names, "~/"+l.Name)
		}
		c.pf("These home links point into it and will be empty until it's mounted again: %s\n", listShort(names, 6))
	}
	users, full := procsUsing(mp)
	if len(users) > 0 {
		c.pf("In use now by: %s. Close them first, or unmounting will fail.\n", listShort(users, 5))
	} else if !full && !c.apply {
		c.pl("(Only your own programs were checked; the full check happens when you apply.)")
	}
	if !c.apply {
		c.pl("\n(dry run: nothing unmounted)")
		return nil
	}
	if err := needRoot("unmounting"); err != nil {
		return err
	}
	if err := doUnmount(mp); err != nil {
		return err
	}
	c.pf("✓ unmounted %s. It's safe to unplug the drive now.\n", mp)
	return nil
}

// ---- rename: label and mount point --------------------------------------------

type labelTool struct {
	max         int  // bytes
	needUnmount bool // relabelling needs the drive unmounted
	upper       bool // FAT: labels are upper case
	set         func(dev, mp, label string) []string
	installHint string
}

var labelTools = map[string]labelTool{
	"ext2": {16, false, false, func(d, _, l string) []string { return []string{"e2label", d, l} }, "e2fsprogs"},
	"ext3": {16, false, false, func(d, _, l string) []string { return []string{"e2label", d, l} }, "e2fsprogs"},
	"ext4": {16, false, false, func(d, _, l string) []string { return []string{"e2label", d, l} }, "e2fsprogs"},
	"btrfs": {255, false, false, func(d, mp, l string) []string {
		if mp != "" {
			return []string{"btrfs", "filesystem", "label", mp, l}
		}
		return []string{"btrfs", "filesystem", "label", d, l}
	}, "btrfs-progs"},
	"xfs": {12, false, false, func(d, mp, l string) []string {
		if mp != "" {
			return []string{"xfs_io", "-c", "label -s " + l, mp}
		}
		return []string{"xfs_admin", "-L", l, d}
	}, "xfsprogs"},
	"vfat":  {11, true, true, func(d, _, l string) []string { return []string{"fatlabel", d, l} }, "dosfstools"},
	"exfat": {15, true, false, func(d, _, l string) []string { return []string{"exfatlabel", d, l} }, "exfatprogs"},
	"ntfs":  {128, true, false, func(d, _, l string) []string { return []string{"ntfslabel", d, l} }, "ntfs-3g"},
	"ntfs3": {128, true, false, func(d, _, l string) []string { return []string{"ntfslabel", d, l} }, "ntfs-3g"},
	"swap":  {16, true, false, func(d, _, l string) []string { return []string{"swaplabel", "-L", l, d} }, "util-linux"},
}

// Folders a drive must not be mounted on.
var mountForbidden = []string{"/proc", "/sys", "/dev", "/boot", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32",
	"/lib64", "/snap", "/var", "/tmp", "/run/user", "/root"}

func checkNewMountPoint(newMP, oldMP string, ents []IdxEntry) error {
	if !strings.HasPrefix(newMP, "/") {
		return fail("the new mount point must start with /")
	}
	if newMP == "/" || ownProtected[newMP] || systemMounts[newMP] {
		return fail("%s is a system folder", newMP)
	}
	for _, p := range mountForbidden {
		if under(newMP, p) {
			return fail("a drive can't be mounted inside %s; /mnt/NAME or /media/NAME are usual", p)
		}
	}
	if oldMP != "" && under(newMP, oldMP) {
		return fail("the new mount point can't be inside the old one")
	}
	for i, ie := range ents {
		if ie.E.File != oldMP && ie.E.Enabled && ie.E.File == newMP {
			return fail("%s is already used by another fstab entry (#%d)", newMP, i+1)
		}
	}
	if mountedPoints()[newMP] {
		return fail("something is already mounted at %s", newMP)
	}
	if fi, err := os.Lstat(newMP); err == nil {
		if !fi.IsDir() {
			return fail("%s exists and isn't a folder", newMP)
		}
		if !isEmptyDir(newMP) {
			return fail("%s already has files in it; choose an empty or new folder", newMP)
		}
	}
	return nil
}

func validLabel(l string, t labelTool, fstype string) (string, error) {
	if t.upper {
		l = strings.ToUpper(l)
	}
	if strings.TrimSpace(l) == "" {
		return "", fail("the new name can't be empty")
	}
	if strings.ContainsAny(l, "/\\\"'\x00\n\t") {
		return "", fail("names can't contain / \\ quotes or tabs")
	}
	if len(l) > t.max {
		return "", fail("%s drives allow names of up to %d characters (\"%s\" is %d)", fstype, t.max, l, len(l))
	}
	return l, nil
}

func (c *Ctx) cmdRename(args []string) error {
	a, err := parseArgs(args, "label=", "mountpoint=", "expect=")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 || (!a.has("label") && !a.has("mountpoint")) {
		return fail("usage: rename TARGET [--label NAME] [--mountpoint /mnt/NEW]   (TARGET: mount point, # or device)")
	}
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	ents := fs.Entries()
	mounted := mountedPoints()

	// what to rename: an fstab entry, a mounted folder, or a device
	var ie *IdxEntry
	var dev, mp, fstype string
	if x, e := findExpected(fs, a); e == nil {
		ie = &x
		mp, fstype = x.E.File, x.E.Fstype
		dev = resolve(x.E.Spec)
	} else if a.str("expect") != "" {
		return e
	} else if d := deviceFor(a.pos[0]); d != nil {
		dev, fstype = d.Path, d.Fstype
		if len(d.Mounts) > 0 {
			mp = d.Mounts[0]
		}
	} else if t := filepath.Clean(a.pos[0]); mounted[t] {
		mp = t
		for _, d := range lsblk() {
			for _, m := range d.Mounts {
				if m == t {
					dev, fstype = d.Path, d.Fstype
				}
			}
		}
	}
	if dev == "" && mp == "" {
		return fail("nothing matches '%s' (use a mount point, # from 'list', or a device like /dev/sdb1)", a.pos[0])
	}
	if ie != nil && (fstype == "auto" || fstype == "") {
		for _, d := range lsblk() {
			if realpath(d.Path) == dev {
				fstype = d.Fstype
			}
		}
	}
	isMounted := mp != "" && mounted[mp]
	if ie != nil && !isMounted {
		mp = ie.E.File
	}

	// ---- label
	newLabel, oldLabel := "", ""
	var tool labelTool
	if a.has("label") {
		if dev == "" || dev == "network" || dev == "pseudo" || !strings.HasPrefix(dev, "/dev/") {
			return fail("only a drive or partition has a name to change (this is %s)", nameOf(&Entry{Spec: dev, File: mp}))
		}
		var ok bool
		tool, ok = labelTools[fstype]
		if !ok {
			return fail("fstab Manager can't rename %s drives", fstype)
		}
		if newLabel, err = validLabel(a.str("label"), tool, fstype); err != nil {
			return err
		}
		if !have(tool.set(dev, "", newLabel)[0]) {
			return fail("renaming %s drives needs %s; install it with: sudo apt install %s (or dnf)", fstype,
				tool.set(dev, "", newLabel)[0], tool.installHint)
		}
		for _, d := range lsblk() {
			if realpath(d.Path) == realpath(dev) {
				oldLabel = d.Label
			} else if d.Label == newLabel {
				return fail("%s is already called \"%s\"; two drives with one name confuse anything that finds drives by name", d.Path, newLabel)
			}
		}
		if newLabel == oldLabel {
			return fail("it's already called \"%s\"", newLabel)
		}
		if fstype == "swap" && swapDevices()[realpath(dev)] {
			return fail("turn this swap off on the Swap tab before renaming it")
		}
	}

	// ---- mount point
	newMP := ""
	if a.has("mountpoint") {
		if ie == nil {
			return fail("only drives in fstab can get a new mount point; add it to fstab first")
		}
		if ie.E.Fstype == "swap" || mp == "none" {
			return fail("swap has no mount point")
		}
		if systemMounts[mp] || ownProtected[mp] {
			return fail("%s is part of the system and can't be moved", mp)
		}
		newMP = filepath.Clean(a.str("mountpoint"))
		if newMP == mp {
			newMP = ""
		} else if err := checkNewMountPoint(newMP, mp, ents); err != nil {
			return err
		}
	}
	if newLabel == "" && newMP == "" {
		return fail("nothing to change")
	}
	needUnmount := isMounted && (newMP != "" || (newLabel != "" && tool.needUnmount))
	if needUnmount {
		if why := unmountBlockers(mp); len(why) > 0 {
			return fail("it has to be unmounted for this, but can't be: %s", strings.Join(why, "; "))
		}
	}

	// ---- fstab changes
	var changes []string
	if ie != nil {
		e := ie.E
		if newLabel != "" && strings.EqualFold(e.Spec, "LABEL="+oldLabel) {
			e.Spec = "LABEL=" + newLabel
			changes = append(changes, "the fstab line finds the drive by name, so it's updated to LABEL="+newLabel)
		}
		if newMP != "" {
			e.File = newMP
		}
		fs.Replace(ie.Idx, e)
	}
	if newMP != "" {
		for _, x := range ents {
			if x.Idx == ie.Idx {
				continue
			}
			e := x.E
			ch := false
			if under(e.File, mp) {
				e.File = newMP + strings.TrimPrefix(e.File, mp)
				ch = true
			}
			if strings.HasPrefix(e.Spec, "/") && under(e.Spec, mp) {
				e.Spec = newMP + strings.TrimPrefix(e.Spec, mp)
				ch = true
			}
			if ch {
				fs.Replace(x.Idx, e)
				changes = append(changes, "the line for "+nameOf(x.E)+" refers to a folder on it, so it moves too")
			}
		}
	}
	var links []LinkInfo
	if newMP != "" {
		links = linksInto(mp)
	}

	// ---- plan
	what := mp
	if what == "" {
		what = dev
	}
	c.pf("Will change %s:\n", what)
	step := 1
	if needUnmount {
		c.pf("  %d. Unmount it\n", step)
		step++
	}
	if newLabel != "" {
		from := "(no name)"
		if oldLabel != "" {
			from = "\"" + oldLabel + "\""
		}
		c.pf("  %d. Rename the drive from %s to \"%s\"", step, from, newLabel)
		if tool.upper && a.str("label") != newLabel {
			c.pf(" (FAT names are upper case)")
		}
		c.pl()
		step++
	}
	if newMP != "" {
		c.pf("  %d. Move its mount point from %s to %s\n", step, mp, newMP)
		step++
	}
	if len(links) > 0 {
		var names []string
		for _, l := range links {
			names = append(names, "~/"+l.Name)
		}
		c.pf("  %d. Point these home links at the new place: %s\n", step, listShort(names, 6))
		step++
	}
	if needUnmount {
		c.pf("  %d. Mount it again\n", step)
	}
	for _, ch := range changes {
		c.pl("Note: " + ch + ".")
	}
	if needUnmount {
		if users, full := procsUsing(mp); len(users) > 0 {
			c.pf("In use now by: %s. Close them first, or unmounting will fail.\n", listShort(users, 5))
		} else if !full && !c.apply {
			c.pl("(Only your own programs were checked; the full check happens when you apply.)")
		}
	}
	c.pl("")
	fstabChanged := fs.Text() != parseFstab(mustRead()).Text()
	if newMP != "" {
		c.pending = map[string]bool{newMP: true}
	}
	if !c.apply {
		if fstabChanged {
			return c.writeFstab(fs.Text(), "rename "+what, nil)
		}
		c.pl("fstab doesn't change: it finds this drive by UUID or device, not by name.")
		c.pl("\n(dry run: nothing changed)")
		return nil
	}
	if err := needRoot("renaming a drive"); err != nil {
		return err
	}

	// ---- do it
	remount := func() {
		if needUnmount {
			if err := c.doMount(mp); err != nil {
				c.pf("✗ couldn't mount %s again: %v\n", mp, err)
			}
		}
	}
	if needUnmount {
		if err := doUnmount(mp); err != nil {
			return fail("%v; nothing was changed", err)
		}
		c.pf("✓ unmounted %s\n", mp)
	}
	labelMP := ""
	if isMounted && !needUnmount {
		labelMP = mp
	}
	if newLabel != "" {
		cmd := tool.set(dev, labelMP, newLabel)
		if o, er, code := runCmd(cmd[0], cmd[1:]...); code != 0 {
			remount()
			return fail("renaming failed: %s; nothing was changed", strings.TrimSpace(er+" "+o))
		}
		c.pf("✓ renamed %s to \"%s\"\n", dev, newLabel)
		if have("udevadm") {
			runCmd("udevadm", "trigger", "--action=change", dev) // so /dev/disk/by-label and file managers see it
			runCmd("udevadm", "settle", "--timeout=5")
		}
	}
	if fstabChanged {
		c.quietNext, c.partialUndo = true, true
		if err := c.writeFstab(fs.Text(), "rename "+what, nil); err != nil {
			if newLabel != "" {
				cmd := tool.set(dev, labelMP, oldLabel)
				runCmd(cmd[0], cmd[1:]...)
				c.pl("Put the old name back, because fstab couldn't be updated.")
			}
			remount()
			return err
		}
	}
	if len(links) > 0 {
		home := homeDir()
		var names []string
		for _, l := range links {
			names = append(names, l.Name)
		}
		c.snapBefore(home, names, "rename "+what)
		for _, l := range links {
			target := newMP + strings.TrimPrefix(l.AbsTarget, mp)
			if err := makeSymlink(target, filepath.Join(home, l.Name)); err != nil {
				c.pf("✗ couldn't repoint ~/%s: %v\n", l.Name, err)
			} else {
				c.pf("✓ ~/%s → %s\n", l.Name, target)
			}
		}
	}
	if needUnmount {
		target := mp
		if newMP != "" {
			target = newMP
		}
		if err := c.doMount(target); err != nil {
			return fail("the changes are made, but mounting %s failed: %v. Try Mount now on the Mounts tab", target, err)
		}
		c.pf("✓ mounted at %s\n", target)
		if newMP != "" && isEmptyDir(mp) && !mountedPoints()[mp] {
			if os.Remove(mp) == nil {
				c.pf("✓ removed the old, empty folder %s\n", mp)
			}
		}
	} else if newMP != "" && !isMounted {
		os.MkdirAll(newMP, 0o755)
		c.pf("✓ made %s (it isn't mounted now; use Mount now)\n", newMP)
	}
	return nil
}

func mustRead() string {
	t, _ := readFstab()
	return t
}
