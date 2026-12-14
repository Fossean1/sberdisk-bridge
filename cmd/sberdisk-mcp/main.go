// Command sberdisk-mcp is a Model Context Protocol (MCP) server that lets AI
// agents (Claude Desktop, Cursor and other MCP clients) work with a SberDisk
// account. It speaks MCP over stdio and runs on the user's own machine only.
//
// Authentication: set SBERDISK_COOKIE to the value of the "Cookie" request
// header copied from a logged-in browser session, point -cookie-file at a
// file that contains it, or pass -cookie-keyring to use the session the tray
// app (sberdisk-tray) saved in the system secret store. No password is ever
// used, and the session never leaves the machine.
//
// By default the server offers read tools plus upload and mkdir. Moving items
// to the trash and renaming are off unless -allow-destructive is given;
// -read-only turns off every tool that changes the disk.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sergio-zerg/sberdisk-bridge/internal/session"
	"github.com/sergio-zerg/sberdisk-bridge/pkg/sberdisk"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

// Default size limits for tool payloads.
const (
	defaultMaxReadBytes   = 1 << 20  // 1 MiB of text returned by "read"
	defaultMaxUploadBytes = 10 << 20 // 10 MiB accepted by "upload"
)

// config holds the command-line settings.
type config struct {
	root             string
	cookieFile       string
	cookieKeyring    bool
	readOnly         bool
	allowDestructive bool
	maxReadBytes     int64
	maxUploadBytes   int64
	version          bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)

	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, "sberdisk-mcp:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}

	if err != nil {
		return err
	}

	if cfg.version {
		_, err := fmt.Fprintln(stdout, Version)

		return err
	}

	cookie, err := loadCookie(getenv, cfg.cookieFile)
	if err != nil {
		return err
	}

	if cookie == "" && cfg.cookieKeyring {
		if cookie, err = keyringCookie(); err != nil {
			return err
		}
	}

	client, err := sberdisk.New(cookie)
	if err != nil {
		return fmt.Errorf("%w (set SBERDISK_COOKIE, -cookie-file or -cookie-keyring)", err)
	}

	return newServer(client, cfg).Run(ctx, &mcp.StdioTransport{})
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	cfg := config{}

	fs := flag.NewFlagSet("sberdisk-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.root, "root", "/", "only allow access to this folder and below")
	fs.StringVar(&cfg.cookieFile, "cookie-file", "", "read the session cookie from this file instead of SBERDISK_COOKIE")
	fs.BoolVar(&cfg.cookieKeyring, "cookie-keyring", false,
		"if no cookie is given otherwise, use the session sberdisk-tray saved in the system secret store")
	fs.BoolVar(&cfg.readOnly, "read-only", false, "offer only tools that do not change the disk")
	fs.BoolVar(&cfg.allowDestructive, "allow-destructive", false, "also offer trash and rename")
	fs.Int64Var(&cfg.maxReadBytes, "max-read-bytes", defaultMaxReadBytes, "largest amount of text returned by read")
	fs.Int64Var(&cfg.maxUploadBytes, "max-upload-bytes", defaultMaxUploadBytes, "largest file accepted by upload")
	fs.BoolVar(&cfg.version, "version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	// The root is operator configuration, not tool input: resolve dot
	// segments with path.Clean first, then validate (lookalike dot-dot
	// names are still rejected by CleanPath).
	root, err := sberdisk.CleanPath(path.Clean(cfg.root))
	if err != nil {
		return cfg, fmt.Errorf("-root: %w", err)
	}

	cfg.root = root

	if cfg.maxReadBytes <= 0 || cfg.maxUploadBytes <= 0 {
		return cfg, errors.New("-max-read-bytes and -max-upload-bytes must be positive")
	}

	return cfg, nil
}

// loadCookie returns the session cookie from the environment or, if a file is
// given and the variable is empty, from that file.
func loadCookie(getenv func(string) string, file string) (string, error) {
	if c := strings.TrimSpace(getenv("SBERDISK_COOKIE")); c != "" || file == "" {
		return c, nil
	}

	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return "", fmt.Errorf("read cookie file: %w", err)
	}

	return strings.TrimSpace(string(raw)), nil
}

// keyringCookie is replaced in tests.
var keyringCookie = func() (string, error) {
	c, err := session.Keyring{}.Load()
	if errors.Is(err, session.ErrNone) {
		return "", errors.New("no session in the system secret store: sign in with sberdisk-tray first")
	}

	return c, err
}
