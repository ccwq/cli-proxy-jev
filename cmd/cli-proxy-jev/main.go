package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ccwq/cli-proxy-jev/internal/gateway"
)

func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "path to the YAML configuration file")
	flag.StringVar(&configPath, "c", "", "shorthand for --config")
	var host string
	flag.StringVar(&host, "host", "0.0.0.0", "IPv4 bind address")
	flag.StringVar(&host, "H", "0.0.0.0", "shorthand for --host")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), `Usage: cli-proxy-jev (--config | -c) <path> [(--host | -H) <IPv4 address>]

  --config, -c  Path to an existing CPA configuration or a standalone YAML file.
  --host, -H    IPv4 bind address (default: 0.0.0.0).
  --help, -h    Show this help.`)
	}
	flag.Parse()

	if configPath == "" {
		log.Fatal("--config (or -c) is required")
	}
	path, err := filepath.Abs(configPath)
	if err != nil {
		log.Fatal("invalid configuration path")
	}
	handler, port, err := gateway.NewHandler(path)
	if err != nil {
		log.Fatal(err)
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil {
		log.Fatal("--host (or -H) must be an IPv4 address")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(ip.To4().String(), strconv.Itoa(port)))
	if err != nil {
		log.Fatalf("could not open gateway listener: %v", err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      50 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	log.Printf("cli-proxy-jev listening on %s", listener.Addr())
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("gateway HTTP server stopped unexpectedly")
	}
}
