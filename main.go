// Downpour is a download manager that runs on your own computer. The window
// is a page served only to this computer.
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const defaultPort = "17890" // also written in extension/background.js

func alreadyRunning(addr string) bool {
	c := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	resp, err := c.Get("http://" + addr + "/hello")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	return string(b) == "downpour"
}

func run() error {
	port := os.Getenv("DOWNPOUR_PORT")
	if port == "" {
		port = defaultPort
	}
	addr := "127.0.0.1:" + port
	show := func() {
		if os.Getenv("DOWNPOUR_NO_WINDOW") == "" {
			if err := openWindow("http://" + addr + "/"); err != nil {
				alert("Downpour is running. Open http://" + addr + " in your browser.")
			}
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if alreadyRunning(addr) {
			show()
			return nil
		}
		return fmt.Errorf("Downpour couldn't start because another program is using port %s.\n\n%v", port, err)
	}
	data := os.Getenv("DOWNPOUR_DATA")
	if data == "" {
		cfg, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		data = filepath.Join(cfg, "Downpour")
	}
	m, err := NewManager(data)
	if err != nil {
		return err
	}
	ctx, quit := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer quit()
	srv := &http.Server{Handler: newServer(m, addr, quit), ReadHeaderTimeout: 10 * time.Second}
	m.Start()
	go srv.Serve(ln)
	fmt.Println("Downpour is running at http://" + addr)
	show()
	<-ctx.Done()
	time.Sleep(200 * time.Millisecond) // let the Quit reply reach the window
	srv.Close()
	m.Close()
	return nil
}

func main() {
	if err := run(); err != nil {
		alert(err.Error())
		os.Exit(1)
	}
}
