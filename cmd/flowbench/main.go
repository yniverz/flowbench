// Command flowbench is a small web UI for running and comparing many ComfyUI workflows.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/server"
	"github.com/yniverz/flowbench/internal/store"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const usage = `flowbench - a workbench for ComfyUI workflows

Usage:
  flowbench              run the server (configured via FLOWBENCH_* environment variables)
  flowbench healthcheck  exit 0 if the running instance answers
  flowbench version      print the version

Environment:
  FLOWBENCH_COMFYUI_URL  ComfyUI base URL (default http://127.0.0.1:8188)
  FLOWBENCH_LISTEN       listen address (default :8080)
  FLOWBENCH_DATA         data directory: library, runs, workflows (default /data)
  FLOWBENCH_WORKFLOWS    workflow directory (default $FLOWBENCH_DATA/workflows)
  FLOWBENCH_TITLE        page title (default flowbench)
  FLOWBENCH_PROXY_KEY    if set, requests must carry it in the X-Flowbench-Key header
  FLOWBENCH_USER_HEADER  header with the signed-in user's identity from the auth proxy, e.g. X-NetBird-User
                         (enables users; needs FLOWBENCH_PROXY_KEY)
  FLOWBENCH_ADMINS       comma-separated identities that are always admins (the first one gets old data)
  FLOWBENCH_OLLAMA_URL   Ollama server for the prompt chat, e.g. http://127.0.0.1:11434, several comma-separated (empty = no Assist tab)
  FLOWBENCH_OLLAMA_MODEL default model for Assist (empty = the largest model that can see images)

See https://github.com/yniverz/flowbench`

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		case "healthcheck":
			os.Exit(healthcheck())
		case "help", "-h", "--help":
			fmt.Println(usage)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s\n", os.Args[1], usage)
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "flowbench:", err)
		os.Exit(1)
	}
}

func run() error {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	c, err := comfy.New(env("FLOWBENCH_COMFYUI_URL", "http://127.0.0.1:8188"))
	if err != nil {
		return err
	}
	proxyKey := os.Getenv("FLOWBENCH_PROXY_KEY")
	userHeader := strings.TrimSpace(os.Getenv("FLOWBENCH_USER_HEADER"))
	if userHeader != "" && proxyKey == "" {
		return fmt.Errorf("FLOWBENCH_USER_HEADER needs FLOWBENCH_PROXY_KEY: without it anyone reaching flowbench could claim any identity")
	}
	admins := map[string]bool{}
	var firstAdmin string
	for _, a := range strings.Split(os.Getenv("FLOWBENCH_ADMINS"), ",") {
		if a = store.NormalizeIdentity(a); a != "" {
			admins[a] = true
			if firstAdmin == "" {
				firstAdmin = a
			}
		}
	}
	// data from before multi-user support belongs to the first admin (single-user mode: the local user)
	migrateTo := store.LocalUserID
	if userHeader != "" {
		migrateTo = ""
		if firstAdmin != "" {
			migrateTo = store.UserIDFor(firstAdmin)
		}
	}
	st, err := store.Open(env("FLOWBENCH_DATA", "/data"), os.Getenv("FLOWBENCH_WORKFLOWS"), migrateTo)
	if err != nil {
		return err
	}
	if userHeader != "" && firstAdmin != "" {
		if _, err := st.Users.Touch(store.UserIDFor(firstAdmin), firstAdmin); err != nil {
			return err
		}
	}
	if userHeader != "" && len(admins) == 0 {
		slog.Warn("multi-user mode without FLOWBENCH_ADMINS: nobody can manage workflows")
	}
	var oc *ollama.Client
	if u := strings.TrimSpace(os.Getenv("FLOWBENCH_OLLAMA_URL")); u != "" {
		if oc, err = ollama.New(u); err != nil {
			return err
		}
	}
	srv := server.New(server.Config{
		Title:      env("FLOWBENCH_TITLE", "flowbench"),
		ProxyKey:   proxyKey,
		Version:    version,
		UserHeader: userHeader,
		Admins:     admins,
		Ollama:     oc,
		ChatModel:  strings.TrimSpace(os.Getenv("FLOWBENCH_OLLAMA_MODEL")),
	}, c, st)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.Start(ctx)

	addr := env("FLOWBENCH_LISTEN", ":8080")
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	slog.Info("flowbench listening", "addr", addr, "version", version, "comfyui", env("FLOWBENCH_COMFYUI_URL", "http://127.0.0.1:8188"))
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown) // SSE streams end with the context below
	}
	return nil
}

func healthcheck() int {
	addr := env("FLOWBENCH_LISTEN", ":8080")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	cl := &http.Client{Timeout: 4 * time.Second}
	resp, err := cl.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
