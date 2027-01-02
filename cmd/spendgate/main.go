// Command spendgate runs the LLM budget proxy.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/server"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	prices := pricing.Default()
	if cfg.PricingFile != "" {
		if err := prices.LoadFile(cfg.PricingFile); err != nil {
			return fmt.Errorf("PRICING_FILE: %w", err)
		}
	}
	if cfg.PricingJSON != "" {
		if err := prices.LoadJSON([]byte(cfg.PricingJSON)); err != nil {
			return fmt.Errorf("PRICING_JSON: %w", err)
		}
	}

	ctx := context.Background()
	var st store.Store
	if cfg.DatabaseURL != "" {
		pg, err := store.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		st = pg
		log.Info("using postgres store")
	} else {
		st = store.NewMemory()
		log.Warn("DATABASE_URL not set: using in-memory store, data lost on restart")
	}
	defer st.Close()

	if cfg.BootstrapKeys != "" {
		if err := bootstrapKeys(ctx, st, cfg.BootstrapKeys); err != nil {
			return err
		}
	}
	if cfg.AdminToken == "" {
		log.Warn("ADMIN_TOKEN not set: admin API and dashboard data are disabled")
	}

	handler := server.New(cfg, st, prices, log)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		handler.Close(ctx)
	}()
	// Alerts can also go to a key's own alert_overrides.webhook_url
	// with no global webhook configured, so log the settings either
	// way and say whether a global destination exists.
	log.Info("budget alerts enabled", "global_webhook", cfg.AlertWebhookURL != "",
		"anomaly_multiplier", cfg.AnomalyMultiplier,
		"anomaly_baseline_days", cfg.AnomalyBaselineDays,
		"forecast_alert_pct", cfg.ForecastAlertPct)
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "upstream", cfg.UpstreamBaseURL)
		errCh <- srv.ListenAndServe()
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-stop:
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// bootstrapKeys parses SPENDGATE_KEYS entries of the form
// name:secret:monthlyBudgetUSD:rpm:maxOutputTokens:allowedIPs
// separated by commas, e.g. "ci:sg-abc...:50:60:2000:203.0.113.0/24".
// allowedIPs is last and ';'-separated because IPv6 entries contain
// ':' themselves; everything after the 5th field is rejoined.
// Budget, rpm, maxOutputTokens and allowedIPs may be omitted (leave
// a field empty to skip it). Keys are upserted
// by secret hash, so restarts are safe and budget changes in the env
// take effect.
func bootstrapKeys(ctx context.Context, st store.Store, spec string) error {
	for _, entry := range strings.Split(spec, ",") {
		parts := strings.Split(strings.TrimSpace(entry), ":")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("SPENDGATE_KEYS entry %q must be name:secret[:budgetUSD[:rpm[:maxOutputTokens[:allowedIPs]]]]", entry)
		}
		key := store.Key{
			ID: store.NewID("key_"), Name: parts[0],
			Hash: store.HashSecret(parts[1]), CreatedAt: time.Now(),
		}
		if len(parts[1]) > 10 {
			key.Prefix = parts[1][:10]
		} else {
			key.Prefix = parts[1]
		}
		if len(parts) > 2 && parts[2] != "" {
			usd, err := strconv.ParseFloat(parts[2], 64)
			if err != nil || usd < 0 {
				return fmt.Errorf("SPENDGATE_KEYS entry %q: invalid budget", entry)
			}
			key.MonthlyBudgetMicro = pricing.USDToMicro(usd)
		}
		if len(parts) > 3 && parts[3] != "" {
			rpm, err := strconv.Atoi(parts[3])
			if err != nil || rpm < 0 {
				return fmt.Errorf("SPENDGATE_KEYS entry %q: invalid rpm", entry)
			}
			key.RPM = rpm
		}
		if len(parts) > 4 && parts[4] != "" {
			maxOut, err := strconv.ParseInt(parts[4], 10, 64)
			if err != nil || maxOut < 0 {
				return fmt.Errorf("SPENDGATE_KEYS entry %q: invalid maxOutputTokens", entry)
			}
			key.MaxOutputTokens = maxOut
		}
		if len(parts) > 5 {
			ips, err := store.NormalizeAllowedIPs(
				strings.Split(strings.Join(parts[5:], ":"), ";"))
			if err != nil {
				return fmt.Errorf("SPENDGATE_KEYS entry %q: invalid allowedIPs", entry)
			}
			key.AllowedIPs = ips
		}
		if err := st.UpsertKeyByHash(ctx, key); err != nil {
			return fmt.Errorf("bootstrap key %q: %w", parts[0], err)
		}
	}
	return nil
}
