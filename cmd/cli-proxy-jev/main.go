package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/ccwq/cli-proxy-jev/internal/gateway"
)

func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "path to the YAML configuration file")
	flag.StringVar(&configPath, "c", "", "shorthand for --config")
	var host string
	flag.StringVar(&host, "host", "", "override the configured IPv4 bind address")
	flag.StringVar(&host, "H", "", "shorthand for --host")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), `Usage: cli-proxy-jev (--config | -c) <path> [(--host | -H) <IPv4 address>]

  --config, -c  Path to an existing CPA configuration or a standalone YAML file.
  --host, -H    Override the YAML host (default if unset: 0.0.0.0).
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
	handler, listen, err := gateway.NewHandler(path)
	if err != nil {
		log.Fatal(err)
	}
	var hostOverride *string
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "host" || f.Name == "H" {
			hostOverride = &host
		}
	})
	address, err := listen.Address(hostOverride)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp4", address)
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
