package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func main() {
	var (
		addr       = flag.String("addr", ":16161", "HTTP listen address")
		headless   = flag.Bool("headless", false, "Run browser in headless mode")
		browserBin = flag.String("browser-bin", "", "Custom browser executable path")
		userData   = flag.String("user-data-dir", defaultUserDataDir(), "Browser profile directory")
	)
	flag.Parse()

	logger := log.New(os.Stdout, "[163mail-mcp] ", log.LstdFlags|log.Lshortfile)

	service, err := NewMailService(MailServiceConfig{
		Headless:             *headless,
		BrowserBin:           defaultBrowserBinary(*browserBin),
		UserDataDir:          *userData,
		Logger:               logger,
		DebugReportEnabled:   getEnvBool(envDebugReportEnabled, false),
		DebugReportRecipient: os.Getenv(envDebugReportRecipient),
	})
	if err != nil {
		logger.Fatalf("create mail service: %v", err)
	}

	server := NewMCPServer(service, logger)

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           server.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Printf("MCP server listening on %s", *addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatalf("listen: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(ctx); err != nil {
		logger.Printf("http shutdown: %v", err)
	}
	if err := service.Close(); err != nil {
		logger.Printf("mail service shutdown: %v", err)
	}
}

func defaultUserDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "./.163mail-profile"
	}
	return filepath.Join(home, ".163mail-mcp", "browser-profile")
}

func defaultBrowserBinary(browserBin string) string {
	if browserBin != "" {
		return browserBin
	}

	const macChrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(macChrome); err == nil {
		return macChrome
	}
	return ""
}

func getEnvBool(name string, fallback bool) bool {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
}
