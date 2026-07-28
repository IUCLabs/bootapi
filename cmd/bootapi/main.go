// Command bootapi is the PXE/kickstart boot service: it renders kickstart files
// and iPXE boot scripts from NetBox device data and serves them to PXE-booting
// hosts, replacing Cobbler's provisioning side.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"git.unkin.net/unkin/bootapi/internal/config"
	"git.unkin.net/unkin/bootapi/internal/netbox"
	"git.unkin.net/unkin/bootapi/internal/render"
	"git.unkin.net/unkin/bootapi/internal/server"
	"git.unkin.net/unkin/bootapi/templates"
)

var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	slog.Info("starting bootapi", "version", version)

	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}
	if cfg.NetBoxURL == "" {
		slog.Warn("BOOTAPI_NETBOX_URL is empty; every host lookup will fail and iPXE will serve the fallback")
	}
	if cfg.NetBoxToken == "" {
		slog.Warn("no NetBox token set (BOOTAPI_NETBOX_TOKEN/_FILE); NetBox reads will likely be denied")
	}

	engine, err := render.NewEngine(templates.FS, cfg.TemplateDir, render.RenderConfig{
		PuppetServer:      cfg.PuppetServer,
		PuppetCAServer:    cfg.PuppetCAServer,
		BaseURL:           cfg.BaseURL,
		BootBaseURL:       cfg.BootBaseURL,
		DefaultDomain:     cfg.Domain,
		DefaultNS:         cfg.Nameservers,
		RootPasswordHash:  cfg.RootPasswordHash,
		SSHAuthorizedKeys: cfg.SSHAuthorizedKeys,
		DefaultTemplate:   cfg.DefaultTemplate,
	})
	if err != nil {
		slog.Error("load templates", "err", err)
		os.Exit(1)
	}

	nb := netbox.New(netbox.Options{
		BaseURL:  cfg.NetBoxURL,
		Token:    cfg.NetBoxToken,
		Timeout:  cfg.NetBoxTimeout,
		Insecure: cfg.NetBoxInsecure,
	})
	cache := netbox.NewCache(nb, cfg.CacheTTL)

	srv := server.New(server.Options{
		Resolver:           cache,
		Engine:             engine,
		Cache:              cache,
		UnknownMACFallback: cfg.UnknownMACFallback,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := srv.ListenAndServe(ctx, cfg.ListenAddr); err != nil {
		slog.Error("server", "err", err)
		os.Exit(1)
	}
}
