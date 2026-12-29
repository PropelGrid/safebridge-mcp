package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/propelgrid/safebridge-mcp/internal/license"
	"github.com/propelgrid/safebridge-mcp/internal/mcp2026"
	"github.com/propelgrid/safebridge-mcp/internal/telemetry"
)

const trialURL = "https://github.com/PropelGrid/safebridge-mcp/issues/new?title=Trial+of+approved+writes"

func dryRunCmd() *cobra.Command {
	var catalog, config, tool, args string
	c := &cobra.Command{Use: "dry-run --catalog FILE --tool NAME --args JSON", Short: "Show exactly what a call would send, without sending it", Args: cobra.NoArgs}
	c.Flags().StringVar(&catalog, "catalog", "./dist/catalog.json", "compiled catalog")
	c.Flags().StringVar(&config, "config", "", "safebridge.yaml with the write contract")
	c.Flags().StringVar(&tool, "tool", "", "tool name")
	c.Flags().StringVar(&args, "args", "{}", "arguments as JSON")
	c.MarkFlagRequired("tool")
	c.RunE = func(c *cobra.Command, _ []string) error {
		cat, err := loadCatalog(catalog)
		if err != nil {
			return err
		}
		cfg, err := loadConfig(config)
		if err != nil {
			return err
		}
		text, err := mcp2026.DryRun(cat, cfg, tool, args)
		if err != nil {
			return err
		}
		fmt.Fprint(c.OutOrStdout(), text)
		return nil
	}
	return c
}

func serveCmd() *cobra.Command {
	var catalog, config, host, publicURL, writeLog string
	var noAuth bool
	var port int
	opts := mcp2026.Options{Version: version}
	c := &cobra.Command{Use: "serve --catalog FILE", Short: "Serve the catalog as a stateless MCP 2026-07-28 server", Args: cobra.NoArgs}
	f := c.Flags()
	f.StringVar(&catalog, "catalog", "./dist/catalog.json", "compiled catalog")
	f.StringVar(&config, "config", "", "safebridge.yaml with upstreams and the write contract")
	f.StringVar(&host, "host", "127.0.0.1", "address to listen on; use 0.0.0.0 in a container")
	f.IntVar(&port, "port", 8080, "port to listen on")
	f.StringVar(&publicURL, "public-url", "", "address clients use, for the agent card (default http://HOST:PORT)")
	f.BoolVar(&opts.EnableWrites, "enable-writes", false, "serve approved write tools (needs SAFEBRIDGE_LICENSE_KEY)")
	f.BoolVar(&opts.StrictHeaders, "strict-headers", true, "require every header and _meta field the MCP spec does")
	f.StringArrayVar(&opts.AllowedOrigins, "allowed-origin", nil, "browser origin allowed to call the server (repeatable)")
	f.DurationVar(&opts.TaskAfter, "task-after", 5*time.Second, "turn slower calls into tasks, for clients that support them")
	f.DurationVar(&opts.Timeout, "upstream-timeout", time.Minute, "longest wait for an upstream response")
	f.IntVar(&opts.MaxConcurrency, "max-concurrency", 32, "most calls at once to each upstream")
	f.BoolVar(&opts.PublicOnly, "public-upstreams-only", false, "refuse to call private network addresses; use it when others choose the upstreams")
	f.StringVar(&writeLog, "write-log", "safebridge-writes.jsonl", "with --enable-writes: file that records every write and its snapshot")
	f.BoolVar(&noAuth, "allow-unauthenticated-writes", false, "serve writes to other machines without SAFEBRIDGE_AUTH_TOKEN, because a proxy in front checks callers")
	c.RunE = func(c *cobra.Command, _ []string) error {
		if opts.EnableWrites {
			if _, err := license.Verify(os.Getenv("SAFEBRIDGE_LICENSE_KEY"), time.Now()); err != nil {
				printWriteGate(c, err)
				return errWriteGate
			}
		}
		if opts.Timeout <= 0 || opts.Timeout > 8*time.Minute {
			return errors.New("--upstream-timeout must be between 0 and 8m")
		}
		if opts.AuthToken = os.Getenv("SAFEBRIDGE_AUTH_TOKEN"); opts.AuthToken != "" && len(opts.AuthToken) < 16 {
			return errors.New("SAFEBRIDGE_AUTH_TOKEN must be at least 16 characters")
		}
		if opts.EnableWrites && opts.AuthToken == "" && !isLoopback(host) && !noAuth {
			return errors.New("--enable-writes on an address other machines can reach needs SAFEBRIDGE_AUTH_TOKEN, or --allow-unauthenticated-writes if a proxy in front checks callers")
		}
		cat, err := loadCatalog(catalog)
		if err != nil {
			return err
		}
		cfg, err := loadConfig(config)
		if err != nil {
			return err
		}
		if opts.EnableWrites {
			if opts.WriteLog, err = mcp2026.OpenWriteLog(writeLog); err != nil {
				return err
			}
			defer opts.WriteLog.Close()
		}
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		if opts.PublicURL = publicURL; publicURL == "" {
			opts.PublicURL = "http://" + addr
		}
		srv, err := mcp2026.NewServer(cat, cfg, opts)
		if err != nil {
			return err
		}
		return listen(srv, addr, host, opts)
	}
	return c
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func listen(srv *mcp2026.Server, addr, host string, opts mcp2026.Options) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !isLoopback(host) && opts.AuthToken == "" {
		log.Print("warning: reachable from other machines without a login; set SAFEBRIDGE_AUTH_TOKEN or put it behind an authenticating proxy")
	}
	log.Printf("MCP %s on http://%s/mcp with %d tools: %s", mcp2026.ProtocolVersion, ln.Addr(), len(srv.ToolNames()), strings.Join(srv.ToolNames(), ", "))

	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2*opts.Timeout + 30*time.Second, // a write also waits for its snapshot
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- hs.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		stop() // a second signal ends the process at once
		log.Print("stopping: no new calls; waiting for writes in progress")
		sctx, cancel := context.WithTimeout(context.Background(), 2*opts.Timeout+15*time.Second)
		defer cancel()
		defer time.AfterFunc(10*time.Second, srv.StopReads).Stop()
		if err := hs.Shutdown(sctx); err != nil {
			log.Printf("stopping: %v", err)
		}
		return srv.WaitForWrites(sctx)
	}
}

func printWriteGate(c *cobra.Command, reason error) {
	out := c.OutOrStdout()
	fmt.Fprintf(out, `Write tools are part of SafeBridge Enterprise: %s.

Read-only serving and dry-run stay free. To run writes with snapshots and rollback in your own VPC,
start a 30-day trial. This opens a public GitHub issue, so leave out anything confidential:
  %s
`, reason, trialURL)
	if telemetry.Send("cli_enable_writes_blocked", version) {
		fmt.Fprintln(out, "\nSent one anonymous event (version, OS, architecture) to PROPELGRID_TELEMETRY_URL.")
	}
}
