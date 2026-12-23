package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
)

// makeSparse stops Windows from filling the whole file with zeros before the
// first write near its end.
func makeSparse(f *os.File) {
	const fsctlSetSparse = 0x900C4
	var n uint32
	syscall.DeviceIoControl(syscall.Handle(f.Fd()), fsctlSetSparse, nil, 0, nil, 0, &n, nil)
}

// keepAwake resets the idle timer so the laptop doesn't sleep mid-download.
func keepAwake() {
	const esSystemRequired = 1
	kernel32.NewProc("SetThreadExecutionState").Call(esSystemRequired)
}

func alert(msg string) {
	text, _ := syscall.UTF16PtrFromString(msg)
	title, _ := syscall.UTF16PtrFromString("Downpour")
	user32.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x30)
}

func openWindow(link string) error {
	for _, root := range []string{"ProgramFiles(x86)", "ProgramFiles", "LocalAppData"} {
		dir := os.Getenv(root)
		if dir == "" {
			continue
		}
		for _, p := range []string{`Google\Chrome\Application\chrome.exe`, `Microsoft\Edge\Application\msedge.exe`} {
			if exe := filepath.Join(dir, p); exists(exe) {
				if exec.Command(exe, "--app="+link).Start() == nil {
					return nil
				}
			}
		}
	}
	return openPath(link)
}

func openPath(p string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", p).Start()
}

func showInFolder(p string) error {
	cmd := exec.Command("explorer")
	// Explorer has its own quoting rules, so write the command line by hand.
	// A Windows file name can't contain a quote.
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer /select,"` + p + `"`}
	return cmd.Start()
}
