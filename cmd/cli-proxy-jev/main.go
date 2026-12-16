package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ccwq/cli-proxy-jev/internal/gateway"
)

// configPaths collects the repeatable --config/-c values in command line order.
type configPaths []string

func (c *configPaths) String() string { return strings.Join(*c, ",") }

// Set appends one configuration path; an empty path is rejected right away.
func (c *configPaths) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("configuration path must not be empty")
	}
	*c = append(*c, value)
	return nil
}

// reportedError 表示命令行解析失败；原因已经由 flag 包打印过，无需再输出一次。
type reportedError struct{ err error }

func (e reportedError) Error() string { return e.err.Error() }

func (e reportedError) Unwrap() error { return e.err }

func main() {
	paths, hostOverride, err := parseFlags(os.Stderr, os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		var reported reportedError
		if errors.As(err, &reported) {
			os.Exit(1)
		}
		log.Fatal(err)
	}
	absolute := make([]string, 0, len(paths))
	for _, configPath := range paths {
		path, err := filepath.Abs(configPath)
		if err != nil {
			log.Fatal("invalid configuration path")
		}
		absolute = append(absolute, path)
	}
	handler, listen, err := gateway.NewHandler(absolute...)
	if err != nil {
		log.Fatal(err)
	}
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

// parseFlags parses the command line and returns the configuration paths in the
// order they were given, plus the optional listener address override.
func parseFlags(out io.Writer, args []string) ([]string, *string, error) {
	flags := flag.NewFlagSet("cli-proxy-jev", flag.ContinueOnError)
	flags.SetOutput(out)
	var paths configPaths
	flags.Var(&paths, "config", "path to a YAML configuration file; repeatable, at most two files")
	flags.Var(&paths, "c", "shorthand for --config")
	var host string
	flags.StringVar(&host, "host", "", "override the configured IPv4 bind address")
	flags.StringVar(&host, "H", "", "shorthand for --host")
	flags.Usage = func() { usage(flags.Output()) }
	if err := flags.Parse(args); err != nil {
		return nil, nil, reportedError{err: err}
	}
	if len(paths) == 0 {
		return nil, nil, errors.New("--config (or -c) is required")
	}
	if len(paths) > 2 {
		return nil, nil, errors.New("at most two configuration files are supported")
	}
	if flags.NArg() != 0 {
		return nil, nil, errors.New("use --config or -c for each configuration path")
	}
	var hostOverride *string
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "host" || f.Name == "H" {
			hostOverride = &host
		}
	})
	return paths, hostOverride, nil
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage: cli-proxy-jev (--config | -c) <path> [(--config | -c) <path>] [(--host | -H) <IPv4 address>]

  --config, -c  Path to an existing CPA configuration or a standalone YAML file.
                May be given twice; later files override earlier ones.
  --host, -H    Override the YAML host (default if unset: 0.0.0.0).
  --help, -h    Show this help.`)
}
