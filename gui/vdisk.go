package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ---- formats ---------------------------------------------------------------

type vdFormat struct {
	Ext      string // file extension
	Qemu     string // qemu-img format name
	Name     string // shown to people
	Loop     bool   // can be mounted with a loop device (and so from fstab at startup)
	Table    string // partition table made by create: "" (none), "gpt" or "dos"
	MaxSize  int64
	ReadOnly bool
}

var vdFormats = map[string]vdFormat{
	"img":   {"img", "raw", "Plain disk image", true, "", 0, false},
	"raw":   {"raw", "raw", "Plain disk image", true, "", 0, false},
	"iso":   {"iso", "raw", "CD/DVD image", true, "", 0, true},
	"vhd":   {"vhd", "vpc", "VHD (older Windows, Virtual PC)", false, "dos", 2040 * GiB, false},
	"vhdx":  {"vhdx", "vhdx", "VHDX (Windows, Hyper-V)", false, "gpt", 64 * 1024 * GiB, false},
	"vdi":   {"vdi", "vdi", "VDI (VirtualBox)", false, "gpt", 0, false},
	"vmdk":  {"vmdk", "vmdk", "VMDK (VMware)", false, "gpt", 0, false},
	"qcow2": {"qcow2", "qcow2", "qcow2 (QEMU/KVM)", false, "gpt", 0, false},
}

func formatOf(path string) (vdFormat, bool) {
	f, ok := vdFormats[strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))]
	if ok && f.Ext == "vhd" && vhdFixed(path) {
		f.Loop = true // a fixed VHD is a plain image with a 512-byte footer
	}
	return f, ok
}

// vhdFixed: a VHD whose footer says "fixed" (disk type 2) is raw data plus a footer.
func vhdFixed(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() < 512 {
		return false
	}
	b := make([]byte, 512)
	if _, err := f.ReadAt(b, fi.Size()-512); err != nil {
		return false
	}
	return bytes.HasPrefix(b, []byte("conectix")) && binary.BigEndian.Uint32(b[60:64]) == 2
}

// Filesystems a new virtual disk can get, with the tool that makes each.
var vdFS = map[string][]string{
	"ext4": {"mkfs.ext4", "-q", "-F"}, "xfs": {"mkfs.xfs", "-q", "-f"}, "btrfs": {"mkfs.btrfs", "-q", "-f"},
	"exfat": {"mkfs.exfat"}, "vfat": {"mkfs.vfat"}, "ntfs": {"mkfs.ntfs", "-Q", "-q", "-F"},
}
var vdFSMin = map[string]int64{"xfs": 300 * MiB, "btrfs": 128 * MiB}

// Partition types for create: GPT GUIDs and MBR ids.
func partType(table, fs string) string {
	win := fs == "ntfs" || fs == "exfat" || fs == "vfat"
	switch {
	case table == "gpt" && win:
		return "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	case table == "gpt":
		return "0FC63DAF-8483-4772-8E79-3D69D8477DE4"
	case fs == "vfat":
		return "c"
	case win:
		return "7"
	}
	return "83"
}

// ---- partitions inside an image ------------------------------------------------

type vdPart struct {
	N     int
	Start int64 // bytes
	Size  int64
	Type  string
}

// Partition types never mounted by default: EFI, Microsoft reserved, Windows recovery, extended.
var skipPartTypes = map[string]bool{"C12A7328-F81F-11D2-BA4B-00A0C93EC93B": true, "E3C9E316-0B5C-4DB8-817D-F92DF00215AE": true,
	"DE94BBA4-06D1-4D40-A16A-BFD50179D6AC": true, "ef": true, "27": true, "5": true, "f": true, "85": true}

func partitionsOf(path string) []vdPart {
	o, _, code := runCmd("sfdisk", "-J", path)
	if code != 0 {
		return nil
	}
	var j struct {
		PT struct {
			SectorSize int64 `json:"sectorsize"`
			Partitions []struct {
				Node  string `json:"node"`
				Start int64  `json:"start"`
				Size  int64  `json:"size"`
				Type  string `json:"type"`
			} `json:"partitions"`
		} `json:"partitiontable"`
	}
	if json.Unmarshal([]byte(o), &j) != nil {
		return nil
	}
	ss := j.PT.SectorSize
	if ss == 0 {
		ss = 512
	}
	var out []vdPart
	for i, p := range j.PT.Partitions {
		n := i + 1
		if m := regexp.MustCompile(`(\d+)$`).FindString(p.Node); m != "" {
			n, _ = strconv.Atoi(m)
		}
		out = append(out, vdPart{n, p.Start * ss, p.Size * ss, strings.ToUpper(p.Type)})
	}
	return out
}

// choosePart picks partition want (1-based), or the largest one that holds data.
func choosePart(parts []vdPart, want int) (*vdPart, error) {
	if want > 0 {
		for i := range parts {
			if parts[i].N == want {
				return &parts[i], nil
			}
		}
		return nil, fail("the image has no partition %d", want)
	}
	var best *vdPart
	for i := range parts {
		p := &parts[i]
		if skipPartTypes[p.Type] || skipPartTypes[strings.ToLower(p.Type)] {
			continue
		}
		if best == nil || p.Size > best.Size {
			best = p
		}
	}
	if best == nil && len(parts) > 0 {
		return nil, fail("the image only has system partitions (EFI, recovery); choose one with --partition N")
	}
	return best, nil
}

func fsTypeAt(path string, offset int64) string {
	args := []string{"-p", "-s", "TYPE", "-o", "value"}
	if offset > 0 {
		args = append(args, "-O", strconv.FormatInt(offset, 10))
	}
	o, _, _ := runCmd("blkid", append(args, path)...)
	return strings.TrimSpace(o)
}

func hasNTFS3() bool {
	b, _ := os.ReadFile("/proc/filesystems")
	if strings.Contains(string(b), "ntfs3") {
		return true
	}
	rel, _, _ := runCmd("uname", "-r")
	return lexists(filepath.Join("/lib/modules", strings.TrimSpace(rel), "kernel/fs/ntfs3"))
}

// mountTypeOpts: the -t and -o for mounting fs found in an image.
func mountTypeOpts(fs string, ro bool, extra []string) (string, []string, error) {
	opts := append([]string{}, extra...)
	if ro {
		opts = append(opts, "ro")
	}
	t := fs
	switch fs {
	case "ntfs":
		switch {
		case hasNTFS3():
			t = "ntfs3"
		case have("ntfs-3g"):
			t = "ntfs-3g"
		default:
			return "", nil, fail("this disk holds NTFS, and neither the kernel's ntfs3 driver nor ntfs-3g is available")
		}
	case "":
		return "", nil, fail("no filesystem found in the image (it may be empty or encrypted)")
	}
	if fs == "ntfs" || fs == "exfat" || fs == "vfat" {
		if _, uid, gid, err := userIDs(); err == nil {
			opts = append(opts, fmt.Sprintf("uid=%d", uid), fmt.Sprintf("gid=%d", gid))
		}
	}
	return t, opts, nil
}

// ---- what's attached -------------------------------------------------------------

var vdStatePath = "/run/fstabctl/vdisks.json"

type vdAttach struct {
	Image   string `json:"image"`
	Kind    string `json:"kind"` // loop or nbd
	Device  string `json:"device"`
	Mount   string `json:"mount"`
	MadeDir bool   `json:"made_dir"`
}

func loadAttached() []vdAttach {
	var out []vdAttach
	if b, err := os.ReadFile(vdStatePath); err == nil {
		json.Unmarshal(b, &out)
	}
	// drop records whose mount is gone
	m := mountedPoints()
	var keep []vdAttach
	for _, a := range out {
		if m[a.Mount] {
			keep = append(keep, a)
		}
	}
	return keep
}

func saveAttached(list []vdAttach) {
	os.MkdirAll(filepath.Dir(vdStatePath), 0o755)
	b, _ := json.MarshalIndent(list, "", "  ")
	os.WriteFile(vdStatePath, b, 0o644)
}

// loopMounts: image file -> mount point, for images mounted through a loop device.
func loopMounts() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "/dev/loop") {
			continue
		}
		bf, err := os.ReadFile(filepath.Join("/sys/block", filepath.Base(f[0]), "loop/backing_file"))
		if err != nil {
			continue
		}
		img := strings.TrimSuffix(strings.TrimSpace(string(bf)), " (deleted)")
		if _, ok := out[img]; !ok {
			out[img] = unescape(f[1])
		}
	}
	return out
}

type VDisk struct {
	Image    string `json:"image"`
	Format   string `json:"format"`
	Name     string `json:"name"`
	Loop     bool   `json:"loop"` // can mount at startup
	Exists   bool   `json:"exists"`
	Virtual  int64  `json:"virtual"` // disk size
	OnDisk   int64  `json:"on_disk"` // space the file uses
	Mount    string `json:"mount"`   // where it's mounted now
	Entry    int    `json:"entry"`   // fstab entry, 0 = none
	Spec     string `json:"spec"`
	Startup  bool   `json:"startup"` // fstab entry is enabled
	ReadOnly bool   `json:"readonly"`
}

func isImageSpec(e *Entry) bool {
	if e.Fstype == "swap" || !strings.HasPrefix(e.Spec, "/") || strings.HasPrefix(e.Spec, "/dev/") {
		return false
	}
	_, ok := formatOf(e.Spec)
	return ok || e.HasOpt("loop")
}

func imageSizes(path string, f vdFormat) (virtual, onDisk int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0
	}
	onDisk = fi.Size()
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		onDisk = st.Blocks * 512 // sparse images use less than their size
	}
	virtual = fi.Size()
	if f.Qemu != "raw" {
		if f.Loop { // fixed VHD
			virtual = fi.Size() - 512
		} else if have("qemu-img") {
			if o, _, code := runCmd("qemu-img", "info", "--output=json", "-f", f.Qemu, path); code == 0 {
				var j struct {
					V int64 `json:"virtual-size"`
				}
				if json.Unmarshal([]byte(o), &j) == nil && j.V > 0 {
					virtual = j.V
				}
			}
		}
	}
	return
}

func vdiskState(ents []IdxEntry) []VDisk {
	out := []VDisk{}
	seen := map[string]int{}
	loops := loopMounts()
	add := func(img string) *VDisk {
		img = filepath.Clean(img)
		if i, ok := seen[img]; ok {
			return &out[i]
		}
		f, _ := formatOf(img)
		d := VDisk{Image: img, Format: f.Ext, Name: f.Name, Loop: f.Loop, ReadOnly: f.ReadOnly}
		if d.Format == "" {
			d.Format, d.Name, d.Loop = "img", "Disk image", true
		}
		d.Exists = pathExists(img)
		if d.Exists {
			d.Virtual, d.OnDisk = imageSizes(img, f)
		}
		if mp, ok := loops[img]; ok {
			d.Mount = mp
		}
		seen[img] = len(out)
		out = append(out, d)
		return &out[len(out)-1]
	}
	for i, ie := range ents {
		if isImageSpec(ie.E) {
			d := add(ie.E.Spec)
			d.Entry, d.Spec, d.Startup = i+1, ie.E.Spec, ie.E.Enabled
		}
	}
	for _, a := range loadAttached() {
		add(a.Image).Mount = a.Mount
	}
	for img := range loops {
		if _, ok := formatOf(img); ok {
			add(img)
		}
	}
	for _, img := range loadSettings().VirtualDisks {
		add(img)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Image < out[j].Image })
	return out
}

func rememberImage(img string, keep bool) {
	s := loadSettings()
	var list []string
	for _, x := range s.VirtualDisks {
		if x != img {
			list = append(list, x)
		}
	}
	if keep {
		list = append(list, img)
	}
	s.VirtualDisks = list
	saveSettings(s)
}

// ---- the vdisk command -------------------------------------------------------------

var vdForbidden = []string{"/proc", "/sys", "/dev", "/run", "/boot", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32",
	"/lib64", "/snap"}

func (c *Ctx) cmdVdisk(args []string) error {
	if len(args) == 0 {
		return fail("vdisk needs an action: list, create, attach, detach, delete or forget")
	}
	rest := args[1:]
	switch args[0] {
	case "list":
		return c.vdList()
	case "create":
		return c.vdCreate(rest)
	case "attach", "mount":
		return c.vdAttach(rest)
	case "detach", "unmount", "umount":
		return c.vdDetach(rest)
	case "delete":
		return c.vdDelete(rest)
	case "forget":
		return c.vdForget(rest)
	}
	return fail("unknown vdisk action '%s'", args[0])
}

func (c *Ctx) vdList() error {
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	list := vdiskState(fs.Entries())
	if len(list) == 0 {
		c.pl("No virtual disks yet. Make one with: fstabctl vdisk create ~/disks/data.img --size 8G")
		return nil
	}
	var rows [][]string
	for _, d := range list {
		state := "not mounted"
		switch {
		case !d.Exists:
			state = "missing"
		case d.Mount != "":
			state = "mounted at " + d.Mount
		}
		start := "–"
		if d.Startup {
			start = "at startup"
		}
		rows = append(rows, []string{d.Image, d.Format, human(d.Virtual), human(d.OnDisk), state, start})
	}
	c.pl(table([]string{"Image", "Format", "Size", "On disk", "State", "Mounts"}, rows, false))
	return nil
}

func checkImagePath(path string) error { return checkImagePathMk(path, false) }

// checkImagePathMk: mk allows a missing folder inside your home folder (create makes it).
func checkImagePathMk(path string, mk bool) error {
	if !strings.HasPrefix(path, "/") {
		return fail("give the full path of the image, starting with /")
	}
	for _, p := range vdForbidden {
		if under(path, p) {
			return fail("a virtual disk can't go in %s", p)
		}
	}
	if dir := filepath.Dir(path); !isDir(dir) {
		if h := homeDir(); mk && h != "" && dir != h && under(dir, h) && !lexists(dir) {
			return nil
		}
		return fail("folder %s doesn't exist", dir)
	}
	return nil
}

// mkdirAsUser makes the missing folders between your home folder and dir, owned by you.
func mkdirAsUser(dir string) error {
	h := homeDir()
	var missing []string
	for d := dir; d != h && d != "/" && !lexists(d); d = filepath.Dir(d) {
		missing = append([]string{d}, missing...)
	}
	for _, d := range missing {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
		chownToUser(d, false)
	}
	return nil
}

func defaultMountFor(img string) string {
	n := strings.TrimSuffix(filepath.Base(img), filepath.Ext(img))
	n = regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(n, "-")
	if n == "" {
		n = "vdisk"
	}
	return "/mnt/" + n
}

func parseDiskSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fail("give a size like 8G or 500M (not %q)", s)
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	mult := map[string]float64{"K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}[strings.ToUpper(m[2])]
	n := int64(v*mult) / MiB * MiB
	if n < 32*MiB {
		return 0, fail("a virtual disk must be at least 32 MiB")
	}
	return n, nil
}

func (c *Ctx) vdCreate(args []string) error {
	a, err := parseArgs(args, "size=", "fs=", "label=", "mountpoint=", "startup", "no-mount")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 || !a.has("size") {
		return fail("usage: vdisk create PATH --size SIZE [--fs ext4|xfs|btrfs|exfat|vfat|ntfs] [--label NAME] " +
			"[--mountpoint DIR] [--startup]   (PATH ends in .img, .vhdx, .vhd, .vdi, .vmdk or .qcow2)")
	}
	path := filepath.Clean(a.pos[0])
	f, ok := formatOf(path)
	if !ok || f.Ext == "iso" || f.Ext == "raw" {
		return fail("end the file name in .img, .vhdx, .vhd, .vdi, .vmdk or .qcow2, to choose the format")
	}
	if err := checkImagePathMk(path, true); err != nil {
		return err
	}
	if lexists(path) {
		return fail("%s already exists", path)
	}
	newDir := !isDir(filepath.Dir(path))
	size, err := parseDiskSize(a.str("size"))
	if err != nil {
		return err
	}
	if f.MaxSize > 0 && size > f.MaxSize {
		return fail("%s disks can be at most %s", f.Name, human(f.MaxSize))
	}
	fsType := a.str("fs")
	if fsType == "" {
		fsType = "ext4"
		if f.Ext == "vhd" || f.Ext == "vhdx" {
			fsType = "exfat"
			if have("mkfs.ntfs") {
				fsType = "ntfs"
			}
		}
	}
	mk, ok := vdFS[fsType]
	if !ok {
		return fail("choose --fs ext4, xfs, btrfs, exfat, vfat or ntfs")
	}
	if !have(mk[0]) {
		return fail("making %s needs %s, which isn't installed", fsType, mk[0])
	}
	if min := vdFSMin[fsType]; size < min {
		return fail("%s needs at least %s", fsType, human(min))
	}
	if fsType == "vfat" && size > 2048*GiB {
		return fail("FAT disks can be at most 2 TiB; use exfat")
	}
	if f.Qemu != "raw" && !have("qemu-img") {
		return fail("making %s disks needs qemu-img; install it with: sudo apt install qemu-utils (Fedora: qemu-img)", f.Name)
	}
	if f.Table != "" && !have("sfdisk") {
		return fail("making %s disks needs sfdisk (package fdisk or util-linux)", f.Name)
	}
	label := a.str("label")
	if label != "" {
		if t, ok := labelTools[fsType]; ok {
			if label, err = validLabel(label, t, fsType); err != nil {
				return err
			}
		}
	}
	startup := a.has("startup")
	if startup && !f.Loop {
		return fail("only plain .img disks can mount at startup; %s disks are mounted when you need them", f.Name)
	}
	mount := !a.has("no-mount")
	mp := a.str("mountpoint")
	if mp == "" {
		mp = defaultMountFor(path)
	}
	mp = filepath.Clean(mp)
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	if mount || startup {
		if err := checkNewMountPoint(mp, "", fs.Entries()); err != nil {
			return err
		}
	}
	free := freeSpace(nearestDir(filepath.Dir(path)))
	if newDir {
		c.pf("The folder %s is made for you.\n", filepath.Dir(path))
	}
	c.pf("Will create a %s virtual disk at %s: %s, %s", human(size), path, f.Name, fsType)
	if label != "" {
		c.pf(", named \"%s\"", label)
	}
	c.pl(".")
	c.pf("The file starts small and grows as you fill it (%s free there now).\n", human(free))
	if size > free {
		c.pl("Warning: the disk is bigger than the free space; writing past that will fail.")
	}
	if startup {
		c.pf("It's added to fstab and mounted at %s at every startup.\n", mp)
	} else if mount {
		c.pf("Then it's mounted at %s (until you unmount it or restart).\n", mp)
	}
	var newText string
	var entry *Entry
	c.pending = map[string]bool{mp: true}
	if startup {
		entry = imageEntry(path, mp, fsType, nil)
		fs.Append(entry)
		newText = fs.Text()
	}
	if !c.apply {
		if startup {
			c.pl("")
			return c.writeFstab(newText, "vdisk create "+path, nil)
		}
		c.pl("\n(dry run: nothing created)")
		return nil
	}
	if err := needRoot("creating a virtual disk"); err != nil {
		return err
	}
	if newDir {
		if err := mkdirAsUser(filepath.Dir(path)); err != nil {
			return fail("couldn't make %s: %v", filepath.Dir(path), err)
		}
	}
	if err := makeImage(path, f, size, fsType, label); err != nil {
		return fail("couldn't create it: %v", err)
	}
	chownToUser(path, false)
	rememberImage(path, true)
	c.pf("✓ created %s\n", path)
	if startup {
		c.quietNext, c.partialUndo = true, true
		if err := c.writeFstab(newText, "vdisk create "+path, nil); err != nil {
			return err
		}
		made := !pathExists(mp)
		if err := c.doMount(mp); err != nil {
			return fail("created and added to fstab, but mounting failed: %v", err)
		}
		c.ownNewFS(mp, fsType, made)
		c.pf("✓ mounted at %s\n", mp)
		return nil
	}
	if mount {
		made, err := attachImage(path, f, mp, false, 0)
		if err != nil {
			return fail("created, but mounting failed: %v", err)
		}
		c.ownNewFS(mp, fsType, made)
		c.pf("✓ mounted at %s\n", mp)
	}
	return nil
}

// ownNewFS gives a brand-new Linux filesystem's top folder to the user, so they can save files in it.
func (c *Ctx) ownNewFS(mp, fsType string, _ bool) {
	// (ext4 already gets this from mkfs's root_owner; xfs and btrfs need it after mounting)
	if fsType == "xfs" || fsType == "btrfs" || fsType == "ext4" {
		chownToUser(mp, false)
	}
}

// imageEntry is the fstab line for a loop-mountable image.
func imageEntry(img, mp, fsType string, part *vdPart) *Entry {
	opts := []string{"loop", "nofail"}
	if part != nil && part.Start > 0 {
		opts = append(opts, fmt.Sprintf("offset=%d", part.Start), fmt.Sprintf("sizelimit=%d", part.Size))
	}
	if _, o, err := mountTypeOpts(fsType, false, nil); err == nil {
		opts = append(opts, o...)
	}
	if _, holder := fsAt(filepath.Dir(img)); holder != "" && holder != "/" {
		opts = append(opts, "x-systemd.requires-mounts-for="+holder)
	}
	t := fsType
	if t2, _, err := mountTypeOpts(fsType, false, nil); err == nil {
		t = t2
	}
	pass := 0
	if fsType == "ext4" || fsType == "xfs" {
		pass = 2
	}
	return &Entry{Spec: img, File: mp, Fstype: t, Options: strings.Join(opts, ","), Pass: pass, Enabled: true}
}

func makeImage(path string, f vdFormat, size int64, fsType, label string) error {
	mkfs := func(target string, startSector int64) error {
		args := append([]string{}, vdFS[fsType][1:]...)
		switch fsType {
		case "ext4":
			if label != "" {
				args = append(args, "-L", label)
			}
			if _, uid, gid, err := userIDs(); err == nil && invoker() != "" {
				args = append(args, "-E", fmt.Sprintf("root_owner=%d:%d", uid, gid))
			}
		case "xfs", "btrfs":
			if label != "" {
				args = append(args, "-L", label)
			}
		case "exfat":
			if label != "" {
				args = append(args, "-L", label)
			}
		case "vfat":
			if label != "" {
				args = append(args, "-n", label)
			}
			if startSector > 0 {
				args = append(args, "-h", strconv.FormatInt(startSector, 10))
			}
		case "ntfs":
			if label != "" {
				args = append(args, "-L", label)
			}
			if startSector > 0 {
				args = append(args, "-p", strconv.FormatInt(startSector, 10), "-H", "255", "-S", "63")
			}
		}
		if _, er, code := runCmd(vdFS[fsType][0], append(args, target)...); code != 0 {
			return fmt.Errorf("%s: %s", vdFS[fsType][0], strings.TrimSpace(er))
		}
		return nil
	}
	sparse := func(p string, n int64) error {
		fh, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer fh.Close()
		return fh.Truncate(n)
	}
	if f.Table == "" { // plain image: the filesystem fills the file
		if err := sparse(path, size); err != nil {
			return err
		}
		if err := mkfs(path, 0); err != nil {
			os.Remove(path)
			return err
		}
		return nil
	}
	raw := path + ".fstabctl-raw"
	part := path + ".fstabctl-part"
	defer os.Remove(raw)
	defer os.Remove(part)
	if err := sparse(raw, size); err != nil {
		return err
	}
	script := fmt.Sprintf("label: %s\n,,%s\n", f.Table, partType(f.Table, fsType))
	if _, er, code := runCmdIn(script, "sfdisk", "-q", raw); code != 0 {
		return fmt.Errorf("sfdisk: %s", strings.TrimSpace(er))
	}
	parts := partitionsOf(raw)
	if len(parts) != 1 {
		return fmt.Errorf("couldn't read back the partition table")
	}
	p := parts[0]
	if err := sparse(part, p.Size); err != nil {
		return err
	}
	if err := mkfs(part, p.Start/512); err != nil {
		return err
	}
	if _, er, code := runCmd("dd", "if="+part, "of="+raw, "bs=1M", fmt.Sprintf("seek=%d", p.Start/MiB),
		"conv=notrunc,sparse", "status=none"); code != 0 || p.Start%MiB != 0 {
		return fmt.Errorf("copying the filesystem into place failed: %s", strings.TrimSpace(er))
	}
	cargs := []string{"convert", "-f", "raw", "-O", f.Qemu}
	if f.Ext == "vhd" {
		cargs = append(cargs, "-o", "subformat=dynamic")
	}
	if _, er, code := runCmd("qemu-img", append(cargs, raw, path)...); code != 0 {
		os.Remove(path)
		return fmt.Errorf("qemu-img: %s", strings.TrimSpace(er))
	}
	return nil
}

// attachImage mounts an image at mp now (not at startup). Returns whether it made the folder.
func attachImage(img string, f vdFormat, mp string, ro bool, want int) (bool, error) {
	ro = ro || f.ReadOnly
	made := !pathExists(mp)
	if err := os.MkdirAll(mp, 0o755); err != nil {
		return false, err
	}
	undoDir := func() {
		if made {
			os.Remove(mp)
		}
	}
	if f.Loop {
		parts := partitionsOf(img)
		var extra []string
		var off int64
		sizelimit := int64(0)
		if p, err := choosePart(parts, want); err != nil {
			undoDir()
			return false, err
		} else if p != nil {
			off, sizelimit = p.Start, p.Size
		} else if f.Ext == "vhd" {
			if fi, err := os.Stat(img); err == nil {
				sizelimit = fi.Size() - 512
			}
		}
		extra = append(extra, "loop")
		if off > 0 {
			extra = append(extra, fmt.Sprintf("offset=%d", off))
		}
		if sizelimit > 0 {
			extra = append(extra, fmt.Sprintf("sizelimit=%d", sizelimit))
		}
		t, opts, err := mountTypeOpts(fsTypeAt(img, off), ro, extra)
		if err != nil {
			undoDir()
			return false, err
		}
		if _, er, code := runCmd("mount", "-t", t, "-o", strings.Join(opts, ","), img, mp); code != 0 {
			undoDir()
			return false, fmt.Errorf("%s", strings.TrimSpace(er))
		}
		list := loadAttached()
		saveAttached(append(list, vdAttach{img, "loop", "", mp, made}))
		return made, nil
	}
	// other formats: QEMU's network block device
	if !have("qemu-nbd") {
		undoDir()
		return false, fail("%s disks need qemu-nbd; install it with: sudo apt install qemu-utils (Fedora: qemu-img)", f.Name)
	}
	if !isDir("/sys/module/nbd") {
		runCmd("modprobe", "nbd", "max_part=16")
	}
	dev := ""
	for i := 0; i < 16 && dev == ""; i++ {
		b, err := os.ReadFile(fmt.Sprintf("/sys/block/nbd%d/size", i))
		if err == nil && strings.TrimSpace(string(b)) == "0" && !lexists(fmt.Sprintf("/sys/block/nbd%d/pid", i)) {
			dev = fmt.Sprintf("/dev/nbd%d", i)
		}
	}
	if dev == "" {
		undoDir()
		return false, fail("no free network block device (/dev/nbd*); the nbd kernel module may be missing")
	}
	cargs := []string{"--connect=" + dev, "--format=" + f.Qemu}
	if ro {
		cargs = append(cargs, "--read-only")
	}
	if _, er, code := runCmd("qemu-nbd", append(cargs, img)...); code != 0 {
		undoDir()
		return false, fmt.Errorf("qemu-nbd: %s", strings.TrimSpace(er))
	}
	disconnect := func() { runCmd("qemu-nbd", "--disconnect", dev); undoDir() }
	sysSize := filepath.Join("/sys/block", filepath.Base(dev), "size")
	for i := 0; i < 50; i++ {
		if b, _ := os.ReadFile(sysSize); strings.TrimSpace(string(b)) != "0" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if have("udevadm") {
		runCmd("udevadm", "settle", "--timeout=5")
	}
	parts := partitionsOf(dev)
	p, err := choosePart(parts, want)
	if err != nil {
		disconnect()
		return false, err
	}
	src, var0 := dev, []string{}
	var off int64
	if p != nil {
		if node := fmt.Sprintf("%sp%d", dev, p.N); lexists(node) {
			src = node
		} else {
			off = p.Start
			var0 = append(var0, "loop", fmt.Sprintf("offset=%d", p.Start), fmt.Sprintf("sizelimit=%d", p.Size))
		}
	}
	fsType := fsTypeAt(src, off)
	t, opts, err := mountTypeOpts(fsType, ro, var0)
	if err != nil {
		disconnect()
		return false, err
	}
	margs := []string{"-t", t}
	if len(opts) > 0 {
		margs = append(margs, "-o", strings.Join(opts, ","))
	}
	if _, er, code := runCmd("mount", append(margs, src, mp)...); code != 0 {
		disconnect()
		return false, fmt.Errorf("%s", strings.TrimSpace(er))
	}
	list := loadAttached()
	saveAttached(append(list, vdAttach{img, "nbd", dev, mp, made}))
	return made, nil
}

func (c *Ctx) vdAttach(args []string) error {
	a, err := parseArgs(args, "mountpoint=", "readonly", "partition=", "startup")
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: vdisk attach IMAGE [--mountpoint DIR] [--readonly] [--partition N] [--startup]")
	}
	img := filepath.Clean(a.pos[0])
	if err := checkImagePath(img); err != nil {
		return err
	}
	fi, err := os.Stat(img)
	if err != nil || !fi.Mode().IsRegular() {
		return fail("%s isn't a file", img)
	}
	f, ok := formatOf(img)
	if !ok {
		f = vdFormats["img"]
		f.Name = "Disk image"
	}
	want, err := a.intOr("partition", 0)
	if err != nil {
		return err
	}
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	for _, d := range vdiskState(fs.Entries()) {
		if d.Image == img && d.Mount != "" {
			return fail("%s is already mounted at %s", img, d.Mount)
		}
	}
	startup := a.has("startup")
	if startup && !f.Loop {
		return fail("%s disks can't mount at startup (they need qemu-nbd); mount them when you need them", f.Name)
	}
	mp := a.str("mountpoint")
	if mp == "" {
		mp = defaultMountFor(img)
	}
	mp = filepath.Clean(mp)
	var existing *IdxEntry
	for _, ie := range fs.Entries() {
		if ie.E.Spec == img && ie.E.Enabled {
			x := ie
			existing = &x
		}
	}
	if existing != nil {
		if startup {
			return fail("%s is already in fstab; use Mount now on the Mounts tab", img)
		}
		mp = existing.E.File
	} else if err := checkNewMountPoint(mp, "", fs.Entries()); err != nil {
		return err
	}
	ro := a.has("readonly") || f.ReadOnly
	how := "until you unmount it or restart"
	if startup {
		how = "now and at every startup"
	}
	c.pf("Will mount %s (%s) at %s, %s", img, f.Name, mp, how)
	if ro {
		c.pf(", read-only")
	}
	c.pl(".")
	if !f.Loop {
		c.pl("It's connected through qemu-nbd; Unmount disconnects it again.")
	}
	var newText string
	c.pending = map[string]bool{mp: true}
	if startup {
		parts := partitionsOf(img)
		p, err := choosePart(parts, want)
		if err != nil {
			return err
		}
		var off int64
		if p != nil {
			off = p.Start
		}
		fsType := fsTypeAt(img, off)
		if fsType == "" && !c.apply {
			fsType = "auto" // only root may be able to read the image; checked when you apply
		}
		e := imageEntry(img, mp, fsType, p)
		if ro {
			e.Options += ",ro"
		}
		fs.Append(e)
		newText = fs.Text()
	}
	if !c.apply {
		if startup {
			c.pl("")
			return c.writeFstab(newText, "vdisk attach "+img, nil)
		}
		c.pl("\n(dry run: nothing mounted)")
		return nil
	}
	if err := needRoot("mounting a virtual disk"); err != nil {
		return err
	}
	if existing != nil {
		if err := c.doMount(mp); err != nil {
			return fail("mounting failed: %v", err)
		}
	} else if startup {
		c.quietNext, c.partialUndo = true, true
		if err := c.writeFstab(newText, "vdisk attach "+img, nil); err != nil {
			return err
		}
		if err := c.doMount(mp); err != nil {
			return fail("added to fstab, but mounting failed: %v", err)
		}
	} else if _, err := attachImage(img, f, mp, ro, want); err != nil {
		return fail("mounting failed: %v", err)
	}
	rememberImage(img, true)
	c.pf("✓ %s is mounted at %s\n", img, mp)
	return nil
}

func (c *Ctx) vdDetach(args []string) error {
	a, err := parseArgs(args)
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: vdisk detach IMAGE-or-MOUNT-POINT")
	}
	t := filepath.Clean(a.pos[0])
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	var d *VDisk
	for _, x := range vdiskState(fs.Entries()) {
		if x.Image == t || (x.Mount != "" && x.Mount == t) {
			x := x
			d = &x
		}
	}
	if d == nil {
		return fail("no virtual disk matches '%s'", t)
	}
	if d.Mount == "" {
		return fail("%s isn't mounted", d.Image)
	}
	if why := unmountBlockers(d.Mount); len(why) > 0 {
		return fail("can't unmount %s: %s", d.Mount, strings.Join(why, "; "))
	}
	var rec *vdAttach
	list := loadAttached()
	for i := range list {
		if list[i].Mount == d.Mount {
			rec = &list[i]
		}
	}
	c.pf("Will unmount %s from %s", d.Image, d.Mount)
	if rec != nil && rec.Kind == "nbd" {
		c.pf(" and disconnect it")
	}
	c.pl(".")
	if d.Startup {
		c.pl("It mounts again at the next startup (use Disable on the Mounts tab to stop that).")
	}
	if users, _ := procsUsing(d.Mount); len(users) > 0 {
		c.pf("In use now by: %s. Close them first, or unmounting will fail.\n", listShort(users, 5))
	}
	if !c.apply {
		c.pl("\n(dry run: nothing changed)")
		return nil
	}
	if err := needRoot("unmounting a virtual disk"); err != nil {
		return err
	}
	if err := doUnmount(d.Mount); err != nil {
		return err
	}
	var keep []vdAttach
	for _, x := range list {
		if x.Mount != d.Mount {
			keep = append(keep, x)
		}
	}
	saveAttached(keep)
	if rec != nil && rec.Kind == "nbd" {
		runCmd("qemu-nbd", "--disconnect", rec.Device)
	}
	if rec != nil && rec.MadeDir && isEmptyDir(d.Mount) {
		os.Remove(d.Mount)
	}
	c.pf("✓ unmounted %s\n", d.Image)
	return nil
}

func (c *Ctx) vdDelete(args []string) error {
	a, err := parseArgs(args)
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: vdisk delete IMAGE")
	}
	img := filepath.Clean(a.pos[0])
	fs, err := loadFstab()
	if err != nil {
		return err
	}
	var d *VDisk
	for _, x := range vdiskState(fs.Entries()) {
		if x.Image == img {
			x := x
			d = &x
		}
	}
	if d == nil {
		return fail("%s isn't one of your virtual disks; fstab Manager only deletes images it lists", img)
	}
	if d.Mount != "" {
		return fail("unmount it first (it's mounted at %s)", d.Mount)
	}
	if d.Entry > 0 {
		return fail("it's in fstab (entry %d); remove that entry on the Mounts tab first", d.Entry)
	}
	if !d.Exists {
		c.pf("%s is already gone; it's taken off the list.\n", img)
		if c.apply {
			rememberImage(img, false)
		}
		return nil
	}
	c.pf("Will delete %s and everything stored in it (%s on disk). This can't be undone.\n", img, human(d.OnDisk))
	if !c.apply {
		c.pl("\n(dry run: nothing deleted)")
		return nil
	}
	if err := os.Remove(img); err != nil {
		return fail("couldn't delete it: %v", err)
	}
	rememberImage(img, false)
	c.pf("✓ deleted %s\n", img)
	return nil
}

func (c *Ctx) vdForget(args []string) error {
	a, err := parseArgs(args)
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fail("usage: vdisk forget IMAGE")
	}
	img := filepath.Clean(a.pos[0])
	c.pf("Will take %s off the list. The file itself is kept.\n", img)
	if !c.apply {
		c.pl("\n(dry run: nothing changed)")
		return nil
	}
	rememberImage(img, false)
	c.pl("✓ done")
	return nil
}

func nearestDir(d string) string {
	for ; d != "/" && !isDir(d); d = filepath.Dir(d) {
	}
	return d
}
