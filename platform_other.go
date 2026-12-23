//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func makeSparse(*os.File) {} // files are already sparse here
func keepAwake()          {}
func alert(msg string)    { fmt.Fprintln(os.Stderr, msg) }

func start(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func openWindow(link string) error {
	if runtime.GOOS == "darwin" {
		for _, app := range []string{"Google Chrome", "Microsoft Edge"} {
			if exists("/Applications/" + app + ".app") {
				return start("open", "-na", app, "--args", "--app="+link)
			}
		}
		return openPath(link)
	}
	for _, b := range []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge"} {
		if p, err := exec.LookPath(b); err == nil {
			return start(p, "--app="+link)
		}
	}
	return openPath(link)
}

func openPath(p string) error {
	if runtime.GOOS == "darwin" {
		return start("open", p)
	}
	return start("xdg-open", p)
}

func showInFolder(p string) error {
	if runtime.GOOS == "darwin" {
		return start("open", "-R", p)
	}
	return openPath(filepath.Dir(p))
}
