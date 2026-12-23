package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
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

	"github.com/mattn/go-isatty"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/api"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/config"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/db"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/ingest"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/pricing"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/security"
	"github.com/soyaelithia-ui/ai-usage-monitor/internal/sse"
	"github.com/soyaelithia-ui/ai-usage-monitor/web"
)

func main() {
	var subcmd string
	var subArgs []string
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		subcmd = os.Args[1]
		subArgs = os.Args[2:]
	}

	switch subcmd {
	case "hook":
		runHookCommand(subArgs)
		return
	case "hooks":
		os.Exit(runHooksAdminCommand(subArgs))
	case "revoke", "requests", "approve", "deny":
		cfg, err := config.Load()
		if err != nil {
			log.Fatalf("config error: %v", err)
		}
		store, err := db.Open(cfg.DBPath, cfg.MachineKeyPath, nil)
		if err != nil {
			log.Fatalf("database error: %v", err)
		}
		defer store.Close()
		if err := runAccessCommand(store, subcmd, subArgs); err != nil {
			log.Fatalf("%s failed: %v", subcmd, err)
		}
		return
	case "":
		// Server startup mode (optionally with --lan, --local/--no-token, --bind, --port).
	default:
		log.Fatalf("unknown command %q (expected revoke | requests | approve | deny | hook | hooks)", subcmd)
	}

	ov, err := parseServerOverrides(os.Args[1:])
	if err != nil {
		log.Fatalf("flag error: %v", err)
	}
	cfg, err := config.LoadWithOverrides(ov)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	store, err := db.Open(cfg.DBPath, cfg.MachineKeyPath, nil)
	if err != nil {
		log.Fatalf("database error: %v", err)
	}
	defer store.Close()

	if cfg.IngestKey == "" {
		if gen, err := security.GenerateSecret(); err == nil {
			cfg.IngestKey = gen
		}
	}

	resolver := pricing.NewExternalCatalogResolver(
		cfg.PricingCachePath,
		cfg.PricingSyncEnabled,
		cfg.PricingSources,
	)
	store.SetRateResolver(resolver)

	broker := sse.NewBroker()
	mgr := ingest.NewManager(store, cfg, broker.BroadcastChange)
	srv, err := api.NewServer(cfg, store, broker, mgr, web.DistFS())
	if err != nil {
		log.Fatalf("server init error: %v", err)
	}

	addr := net.JoinHostPort(cfg.BindAddr, strconv.Itoa(cfg.Port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	mgr.Start()
	log.Printf("AI Usage Monitor ready on http://%s (auth=%s, lan=%v, db=%s)", addr, cfg.AuthMode, cfg.AllowLAN, cfg.DBPath)
	if isTerminal(os.Stdin) {
		go runTerminalApprovals(store)
	} else {
		log.Printf("aprobación de navegadores: ejecutá `ai-usage-monitor approve <código>` en esta máquina")
	}

	errCh := make(chan error, 2)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	var lanServer *http.Server
	if cfg.LANListenAddr != "" {
		cert, err := security.EnsureTLSCert(cfg.TLSCertPath, cfg.TLSKeyPath)
		if err != nil {
			log.Fatalf("tls init error: %v", err)
		}
		lanServer = &http.Server{
			Addr:              cfg.LANListenAddr,
			Handler:           srv.LANHandler,
			ReadHeaderTimeout: 10 * time.Second,
			TLSConfig: &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12,
			},
		}
		go func() {
			if err := lanServer.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
		log.Printf("LAN HTTPS listener on https://%s", cfg.LANListenAddr)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("shutting down on signal %s", sig)
	case err := <-errCh:
		if err != nil {
			log.Printf("server error: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	if lanServer != nil {
		_ = lanServer.Shutdown(ctx)
	}
	mgr.Stop()
	srv.Close()
}

func runAccessCommand(store *db.Store, subcmd string, args []string) error {
	switch subcmd {
	case "revoke":
		if err := store.Revoke(); err != nil {
			return err
		}
		fmt.Println("Todos los accesos revocados.")
	case "requests":
		reqs, err := store.PendingAccessRequests()
		if err != nil {
			return err
		}
		if len(reqs) == 0 {
			fmt.Println("No hay solicitudes pendientes.")
			return nil
		}
		for _, req := range reqs {
			fmt.Printf("%s  %-15s  expira %s\n", req.Code, req.IP, req.ExpiresAt())
		}
	case "approve", "deny":
		if len(args) != 1 {
			return fmt.Errorf("uso: ai-usage-monitor %s <código>", subcmd)
		}
		req, err := store.DecideAccessRequest(args[0], subcmd == "approve")
		if errors.Is(err, db.ErrAccessRequestNotFound) {
			return errors.New("no hay una solicitud pendiente con ese código")
		}
		if err != nil {
			return err
		}
		if subcmd == "approve" {
			fmt.Printf("Acceso aprobado para %s (%s).\n", req.IP, req.Code)
		} else {
			fmt.Printf("Acceso denegado para %s (%s).\n", req.IP, req.Code)
		}
	}
	return nil
}

// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

// runTerminalApprovals prompts the operator on the server terminal for each new browser request.
func runTerminalApprovals(store *db.Store) {
	reader := bufio.NewReader(os.Stdin)
	asked := map[string]bool{}
	for {
		reqs, err := store.PendingAccessRequests()
		if err == nil {
			pending := make(map[string]bool, len(reqs))
			for _, req := range reqs {
				pending[req.ID] = true
				if asked[req.ID] {
					continue
				}
				fmt.Printf("\n[acceso] Navegador %s solicita acceso (código %s). ¿Permitir? [s/n]: ", req.IP, req.Code)
				line, _ := reader.ReadString('\n')
				asked[req.ID] = true
				answer := strings.ToLower(strings.TrimSpace(line))
				approve := answer == "s" || answer == "si" || answer == "sí" || answer == "y" || answer == "yes"
				deny := answer == "n" || answer == "no"
				if !approve && !deny {
					continue
				}
				if _, err := store.DecideAccessRequest(req.Code, approve); err != nil {
					fmt.Printf("  (la solicitud %s ya no está pendiente)\n", req.Code)
				} else if approve {
					fmt.Printf("  acceso aprobado para %s\n", req.IP)
				} else {
					fmt.Printf("  acceso denegado para %s\n", req.IP)
				}
			}
			for id := range asked {
				if !pending[id] {
					delete(asked, id)
				}
			}
		}
		time.Sleep(time.Second)
	}
}

func parseServerOverrides(args []string) (config.Overrides, error) {
	fs := flag.NewFlagSet("ai-usage-monitor", flag.ContinueOnError)
	lanFlag := fs.Bool("lan", false, "Bind to 0.0.0.0 and allow local-network origins")
	localFlag := fs.Bool("local", false, "Skip browser approval for local-network clients")
	noTokenFlag := fs.Bool("no-token", false, "Alias for --local")
	bindFlag := fs.String("bind", "", "Bind IP address override")
	portFlag := fs.Int("port", 0, "HTTP port override")
	if err := fs.Parse(args); err != nil {
		return config.Overrides{}, err
	}
	if fs.NArg() > 0 {
		return config.Overrides{}, fmt.Errorf("unexpected argument %q (expected subcommand revoke | requests | approve | deny | hook | hooks)", fs.Arg(0))
	}

	var ov config.Overrides
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if *lanFlag {
		ov.AllowLAN = true
		if !visited["bind"] {
			ov.BindAddr = "0.0.0.0"
			ov.HasBind = true
		}
	}
	if *localFlag || *noTokenFlag {
		ov.AuthMode = "local"
		ov.AllowLAN = true
	}
	if visited["bind"] {
		ov.BindAddr = *bindFlag
		ov.HasBind = true
	}
	if visited["port"] {
		ov.Port = *portFlag
		ov.HasPort = true
	}
	return ov, nil
}
