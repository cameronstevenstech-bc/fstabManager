# Beta packages

Ready-to-install packages of **fstab Manager 0.11.0** (desktop app) and **fstabctl 0.11.0** (command-line tool).

> **Beta.** These builds are tested on Ubuntu 24.04 (x86-64) and used on Kubuntu 26.04, but not yet across
> every distribution, desktop and graphics driver. fstab Manager edits `/etc/fstab`, a file your computer needs to
> start. It always shows a preview and makes a backup before any change. Read
> [If something goes wrong](../README.md#if-something-goes-wrong) before you start, and please report problems in
> [Issues](https://github.com/cameronstevenstech-bc/fstabManager/issues).

| File | For |
| --- | --- |
| [`fstab-manager_0.11.0-1_amd64.deb`](fstab-manager_0.11.0-1_amd64.deb) | Desktop app: Pop!_OS, Ubuntu, Debian, Linux Mint (x86-64) |
| [`fstabctl_0.11.0-1_all.deb`](fstabctl_0.11.0-1_all.deb) | Command-line tool: Pop!_OS, Ubuntu, Debian, Linux Mint |
| [`fstab-manager-0.11.0-1.x86_64.rpm`](fstab-manager-0.11.0-1.x86_64.rpm) | Desktop app: Fedora, openSUSE (x86-64) |
| [`fstabctl-0.11.0-1.noarch.rpm`](fstabctl-0.11.0-1.noarch.rpm) | Command-line tool: Fedora, openSUSE |
| [`fstabManager-0.11.0-src.tar.gz`](fstabManager-0.11.0-src.tar.gz) | Source code: everything needed to build both programs |
| [`fstabManager-0.11.0-src.zip`](fstabManager-0.11.0-src.zip) | The same source code as a .zip |
| [`SHA256SUMS`](SHA256SUMS) | Checksums to confirm your download |

## Install

Download the files for your system (open each file above, then **Download raw file**), then in a terminal:

**Pop!_OS, Ubuntu, Debian, Linux Mint**

```sh
cd ~/Downloads
sudo apt install ./fstab-manager_0.11.0-1_amd64.deb ./fstabctl_0.11.0-1_all.deb
```

**Fedora, openSUSE**

```sh
cd ~/Downloads
sudo dnf install ./fstab-manager-0.11.0-1.x86_64.rpm ./fstabctl-0.11.0-1.noarch.rpm
```

The package manager adds anything missing, such as the system's WebKitGTK library. Then open **fstab Manager** from
your application menu.

**Check a download (optional):** put `SHA256SUMS` in the same folder and run `sha256sum -c --ignore-missing SHA256SUMS`.
Each file should say `OK`.

## Requirements

- x86-64 (64-bit Intel or AMD). ARM builds aren't available yet.
- The desktop app needs GTK 3 and WebKitGTK 4.1: Ubuntu 22.04 or newer, Debian 12 or newer, a current Fedora or openSUSE.
- The command-line tool needs Python 3.8 or newer.

## Build from source

The source archives hold the same files as this repository (without these packages). After unpacking:

```sh
cd fstabManager-0.11.0
make test        # Go tests for the desktop app
make packages    # builds the .deb and .rpm files into dist/packages/
```

You need Go 1.24 or newer, GCC, and the GTK 3 and WebKitGTK 4.1 development packages (on Ubuntu and Kubuntu:
`sudo apt install golang build-essential libgtk-3-dev libwebkit2gtk-4.1-dev`). `fstabctl` is a single Python file in `cli/`
and runs as it is. [docs/DEVELOPMENT.md](../docs/DEVELOPMENT.md) has the details.
