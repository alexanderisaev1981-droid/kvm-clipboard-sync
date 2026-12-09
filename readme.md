# KVM Clipboard Sync (Go)

[![Go Version](https://img.shields.io/badge/Go-1.25%2B-00ADD8?logo=go)](https://golang.org)
[![Platform](https://img.shields.io/badge/Platform-Windows-0078D6?logo=windows)](https://microsoft.com/windows)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE.txt)

> **Instant, zero-network clipboard sharing between computers sharing a USB drive via hardware KVM switch.**

A lightweight Windows system-tray utility written in Go that automatically synchronizes the clipboard across PCs using a shared USB flash drive. Perfect for home-office setups, dual-PC streaming, and switching between Work and Personal laptops without internet, cloud, or LAN dependency.

---

## 🚀 The Problem
When using a hardware KVM switch to toggle between two computers (e.g., Work Laptop and Personal PC), you lose the ability to copy-paste text between them:
* Hardware KVM switches redirect USB peripherals physically, but possess no internal memory to transfer clipboard data.
* Network-based clipboard tools (Barrier, Synergy, KDE Connect) often fail in corporate setups due to strict VPN policies, isolated subnets, or company firewall restrictions.

## 💡 The Solution
**KVM Clipboard Sync** turns any standard USB flash drive plugged into your KVM hub into a private, high-speed clipboard relay:

```text
  [ Computer A ]                          [ Computer B ]
   (Work Laptop)                          (Personal PC)
         │                                      │
   [ Ctrl + C ]                                 │
         │                                      │
         ▼                                      ▼
    writes text                            reads text
         │                                      │
         └────────►  [ KVM SWITCH ]  ◄──────────┘
                            │
               [ Shared USB Flash Drive ]
                 (clipboard_sync.txt)
```

1. When you copy text on Computer A, it is written to a sync file on the shared USB flash drive (within ~1 second).
2. When you toggle your KVM switch to Computer B, the tool detects the USB drive, reads the sync file, and updates Computer B's clipboard automatically.

**No LAN, no Wi-Fi, no cloud services, and zero configuration required.**

---

## ⚙️ How the Sync Loop Works

There is **no clipboard event listener** in this program. It is a plain polling
loop — `runSyncLoop()` in [`main.go`](main.go) wakes up **once per second** and
compares the clipboard with the file on the flash drive:

```text
   every 1 second
        |
        v
   1. path      = <selected drive>\clipboard_sync.txt
   2. drive mounted ?      --no-->  skip this tick
   3. currClip  = read the CLIPBOARD
   4. currFile  = read the FILE        (skipped when larger than 2 MB)
        |
        v
   5. FLASH  -->  CLIPBOARD
      if file changed  &&  file != ""  &&  file != clipboard
           -> write file content into the clipboard
           -> remember the new state
           -> END OF TICK        (step 6 is skipped!)
        |
        |  only when step 5 did not run
        v
   6. CLIPBOARD  -->  FLASH
      if clipboard changed  &&  clipboard != ""  &&  size <= 2 MB
         &&  clipboard != file
           -> write clipboard content into the file
```

**Only one direction runs per tick.** Step 5 finishes the iteration, so data
arriving from the other computer is always applied *before* this machine pushes
its own clipboard out. That is what prevents an endless overwrite "echo" between
the two PCs.

### Loop protection

Two in-memory snapshots decide whether anything actually changed:

| Variable | Meaning |
|---|---|
| `lastClipboardContent` | clipboard value seen on the previous tick |
| `lastFileContent` | file value seen on the previous tick |

When the app writes the file **itself**, it immediately records that value into
`lastFileContent`. On the next tick the file no longer looks like it was
"changed by the other PC", so the app never copies its own write back into the
clipboard and never hammers the flash drive in a tight loop.

Both snapshots are updated **only after a successful write**. If
`clipboard.WriteAll()` fails (Windows clipboard is temporarily locked by another
process), the state stays untouched and the transfer is retried on the next
tick — instead of being silently forgotten and then overwritten by stale data.

### Crash-safe writes

The KVM switch is flipped **by hand, at an arbitrary moment** — quite possibly
while the app is writing to the flash drive. That is the real hazard here: the
drive is only ever attached to one computer at a time, so two hosts never write
concurrently, but a switch can always land in the middle of a write.

A plain `os.WriteFile()` truncates the target first and only then fills it, so an
interruption mid-write leaves an empty or half-written `clipboard_sync.txt`.
Without an explicit flush the bytes may also still be sitting in the Windows
write cache, never reaching the media before the drive is switched away.

Writes therefore go through `writeFileAtomic()`:

```text
   clipboard_sync.txt.tmp-<random>    created in the SAME directory
            |  write
            v
        tmp.Sync()                    FlushFileBuffers: bytes are physically
            |                         on the stick before anything is visible
            v
   rename -> clipboard_sync.txt       MoveFileEx(MOVEFILE_REPLACE_EXISTING)
```

The visible file is therefore **either the complete previous content or the
complete new content — never a fragment**. If any step fails, the temp file is
removed, `lastFileContent` stays untouched and the transfer is retried on the
next tick: the same *commit only on success* rule as above.

Orphaned temp files (killed process, or the drive yanked between create and
rename) are swept by `cleanupStaleTempFiles()`. It runs **inside the sync loop
goroutine only** — once per drive, and again every time the drive reappears
after a KVM switch — so it can never race with a write in progress. Temp names
never collide with `clipboard_sync.txt`, so the loop cannot mistake one for real
content either.

### Error reporting

Every failure used to be silent — the loop just retried. These are now surfaced
as tray balloon notifications:

| Key | Reported when |
|---|---|
| `clip-read` | `clipboard.ReadAll()` fails |
| `clip-write` | text from the stick could not be put into the clipboard |
| `file-write` | `writeFileAtomic()` failed — write-protected or full stick, drive pulled out |
| `oversize` | copied text exceeds the 2 MB limit and was skipped |

The loop ticks once per second, so notifications are **throttled per key**: the
first occurrence shows immediately, repeats at most once every 5 minutes, and a
recovery notification appears when the error clears. The tray tooltip mirrors the
same state — `KVM Clipboard Sync: E: — работает` or `... — ошибка (1): ...` — so
a persistent problem stays visible without any popups.

`systray` v1.2.2 exposes no notification API, so `Shell_NotifyIconW` is called
directly against the icon `systray` already registered; its window class
(`SystrayClass`) and icon id (`100`) are fixed inside the library. The window is
looked up by class name **within our own process only**, so no second tray icon
is ever created and another `systray`-based application cannot be hit by
mistake.

### Real-world latency

Because this is polling and not an interrupt, the transfer is not instantaneous:

```text
 PC A:  Ctrl+C
   |      0..1 s   (waits for its own next tick)
   v
 PC A writes clipboard_sync.txt to the flash drive
   |      ~0 s
   v
 PC B:  waits for ITS next tick
   |      0..1 s
   v
 PC B reads the file  ->  updates its own clipboard
```

| Metric | Value |
|---|---|
| Typical end-to-end delay | ~1 second |
| Worst case | ~2 seconds |
| Idle cost per tick | 2 × `os.Stat` + 1 clipboard read |
| Max synced payload | 2 MB |

In practice this is invisible: by the time you flip the KVM switch and reach for
the mouse, the text is already sitting in the target machine's clipboard.

---

## ✨ Features
*   **Zero Dependencies:** Portable single `.exe` binary. No installers, runtimes, or background services required.
*   **System Tray Integration:** Runs quietly in the Windows notification area with negligible memory (~3-5 MB) and 0% CPU at idle.
*   **One-Click Windows Auto-Start:** Toggle `[x] Run on Windows Startup` directly from the tray menu (stored in user registry `HKCU\...\Run`).
*   **Smart Filtered Drive Menu:** The tray menu displays mounted, valid drive letters on your machine, with a manual `Rescan Drives` option on demand.
*   **Reliable Auto-Save:** Remembers your selected drive in `settings.txt` adjacent to the executable — seamlessly compatible with Windows Startup and Task Scheduler.
*   **Flash Storage Protection:** Built-in 2 MB safety cap prevents USB controller wear and system lockups when copying massive database dumps or log files.
*   **Single-Instance Lock:** Built-in loopback socket lock prevents duplicate processes.
*   **Bi-directional Smart Sync:** Sync triggers only when clipboard or file content genuinely changes, avoiding unnecessary disk writes.
*   **Crash-Safe Writes:** Temp file + `fsync` + atomic rename, so flipping the KVM in the middle of a transfer can never leave a truncated `clipboard_sync.txt` on the stick.
*   **Visible Failure Reporting:** Tray balloon notifications and a live tooltip tell you when the clipboard is locked, the stick is write-protected, or the copied text exceeds the 2 MB limit — throttled per error so a persistent failure cannot spam you.

---

## 🛠️ Quick Start

1. **Download** the latest `sync.exe` from [Releases](https://github.com/alexanderisaev1981-droid/kvm-clipboard-sync/releases) (or build from source).
2. **Plug in** your shared USB flash drive into the KVM switch USB hub.
3. **Run** `sync.exe` on **both** computers.
4. **Right-click** the tray icon and select your shared USB drive letter (e.g., `E:` or `Z:`).
5. **Enable Auto-Start:** check `Запускать при старте Windows` in the tray menu so it runs automatically every time.

---

## 🏗️ Building from Source

Requirements:
*   Go 1.25+ — must match `go.mod` and `.github/workflows/build.yml`.
*   **No C toolchain required.** On Windows `systray` talks to the shell through pure
    `syscall` / `golang.org/x/sys/windows` bindings (no CGO), so the build works even
    with `CGO_ENABLED=0`. MinGW/TDM-GCC is only needed if you target Linux or macOS.

```bash
# Clone the repository
git clone https://github.com/alexanderisaev1981-droid/kvm-clipboard-sync.git
cd kvm-clipboard-sync

# Build optimized binary (hides console window, strips debug symbols)
go build -ldflags "-H=windowsgui -s -w" -o sync.exe main.go
```

---

## 📄 License
Distributed under the MIT License. See `LICENSE.txt` for details.
