// costblame — blame the right deploy for your cloud cost spike.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"github.com/prem0x01/costblame/internal/api"
	"github.com/prem0x01/costblame/internal/api/handlers"
	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/demo"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/settings"
	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/internal/tui"
	"github.com/prem0x01/costblame/internal/web"
)

var cfgFile string

func main() {
	root := &cobra.Command{
		Use:   "costblame",
		Short: "Correlate cloud cost spikes with the deployments that caused them",
	}

	root.PersistentFlags().StringVarP(&cfgFile, "config", "c", "", "config file (default: costblame.yaml)")

	root.AddCommand(
		serveCmd(),
		migrateCmd(),
		reportCmd(),
		tuiCmd(),
		userCmd(),
	)

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// migrateCmd applies all pending database migrations and exits.
// Designed to run as a Docker init container before the main service starts.
func migrateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Apply database migrations and exit",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			store, err := sqlitestore.New(cfg.Database.DSN)
			if err != nil {
				return fmt.Errorf("opening store: %w", err)
			}
			defer store.Close()

			if err := store.Migrate(context.Background()); err != nil {
				return fmt.Errorf("migrations failed: %w", err)
			}
			slog.Info("migrations applied successfully")
			return nil
		},
	}
}

// serveCmd starts the full daemon: cost poller, deploy event receiver, correlation engine,
// and HTTP API server all running concurrently.
func serveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Start the costblame daemon (poller + webhook receiver + correlation engine + API)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}

			store, err := sqlitestore.New(cfg.Database.DSN)
			if err != nil {
				return fmt.Errorf("opening store: %w", err)
			}
			defer store.Close()

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			if err := store.Migrate(ctx); err != nil {
				return fmt.Errorf("running migrations: %w", err)
			}

			// Settings entered in the setup UI live in the database (secrets
			// encrypted); the file and environment still win where they are set.
			box, err := settings.LoadBox(settings.KeyPathFor(cfg.Database.DSN))
			if err != nil {
				return fmt.Errorf("loading the settings encryption key: %w", err)
			}
			// User accounts: browsers sign in with a username and password and
			// carry a session cookie; the API token above stays valid for /api only.
			authSvc := auth.NewService(store, auth.Config{
				SessionTTL:     cfg.Auth.SessionTTL,
				IdleTimeout:    cfg.Auth.IdleTimeout,
				BootstrapToken: cfg.Auth.BootstrapToken,
			})

			mgr, err := live.New(cfg, store, settings.NewService(store, box))
			if err != nil {
				return err
			}

			mgr.SetSlackReviewer(handlers.SlackReviewer(store, authSvc))

			// The engine talks to the manager's handles, which follow settings
			// changes without a restart.
			engine := correlate.NewEngine(
				store, mgr.Generator(), mgr.Notifier(),
				cfg.Correlation.Interval,
				cfg.Correlation.MinScoreToStore,
			).WithRescoreWindow(cfg.Correlation.RescoreWindow)

			// Start the cost poller and deploy receivers.
			if err := mgr.Start(ctx); err != nil {
				return err
			}
			go engine.Run(ctx)

			// Start HTTP server (JSON API under /api, browser UI on the clean paths).
			apiToken, generated, err := resolveAPIToken(cfg.Server.APIToken)
			if err != nil {
				return err
			}
			if generated {
				// Shown once so a zero-config install still has a locked /api. It
				// changes on every restart; set server.api_token to pin it.
				slog.Warn("server.api_token not set — generated a temporary token for /api scripts. "+
					"Browsers sign in with a user account instead. "+
					"Set COSTBLAME_SERVER_API_TOKEN to keep it stable across restarts.",
					"token", apiToken)
			}

			setupToken, err := authSvc.InitBootstrap(ctx)
			if err != nil {
				return fmt.Errorf("preparing first-run setup: %w", err)
			}
			if setupToken != "" {
				host := cfg.Server.Host
				if host == "" || host == "0.0.0.0" || host == "::" {
					host = "localhost"
				}
				// The token rides in the fragment, which browsers never send: opening
				// the link fills it in without it reaching a log or a proxy.
				slog.Warn("no users exist yet — open this link to create the first administrator. "+
					"If the page asks for the setup token, it is below (valid until an administrator exists).",
					"url", fmt.Sprintf("http://%s:%d/setup-admin#token=%s", host, cfg.Server.Port, url.QueryEscape(setupToken)), "setup_token", setupToken)
			}
			srv := api.New(cfg.Server.Addr(), apiToken, store, nil,
				web.New(store, web.SystemStatus{},
					web.WithAuth(authSvc, cfg.Server.SecureCookies),
					web.WithSetup(mgr, settings.NewService(store, box)),
					web.WithDemo(demo.New())),
				api.WithAuth(authSvc, cfg.Server.SecureCookies),
				api.WithWebhooks(mgr.Webhooks()))
			slog.Info("costblame started", "addr", cfg.Server.Addr())
			return srv.Start(ctx)
		},
	}
}

// reportCmd prints recent blame edges as a table to stdout. Useful for CI/CD pipelines
// or quick terminal checks without starting the full daemon.
func reportCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Print recent blame edges as a table",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return err
			}
			store, err := sqlitestore.New(cfg.Database.DSN)
			if err != nil {
				return err
			}
			defer store.Close()

			edges, err := store.RecentBlameEdges(context.Background(), limit)
			if err != nil {
				return err
			}

			if len(edges) == 0 {
				fmt.Println("No blame edges found.")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SERVICE\tDELTA\tSCORE\tPR\tAUTHOR\tSTATUS\tWHEN")
			for _, e := range edges {
				service, delta, pr, author, when := "(unknown)", "-", "-", "-", "-"
				if e.CostSnapshot != nil {
					service = e.CostSnapshot.Service
					delta = fmt.Sprintf("%+.1f%%", e.CostSnapshot.DeltaPct)
				}
				if e.DeployEvent != nil {
					pr = fmt.Sprintf("#%d", e.DeployEvent.PRNumber)
					author = "@" + e.DeployEvent.PRAuthor
					when = e.DeployEvent.OccurredAt.Format("Jan 2 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%.0f%%\t%s\t%s\t%s\t%s\n",
					service, delta, e.ConfidenceScore*100, pr, author, string(e.Status), when)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "number of edges to show")
	return cmd
}

// tuiCmd launches the interactive terminal UI.
func tuiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "Open the interactive blame timeline terminal UI",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return err
			}
			store, err := sqlitestore.New(cfg.Database.DSN)
			if err != nil {
				return err
			}
			defer store.Close()

			p := tea.NewProgram(tui.New(store), tea.WithAltScreen())
			_, err = p.Run()
			return err
		},
	}
}

// resolveAPIToken returns the configured API token, or a freshly generated
// random one (generated=true) when none is set, so the UI and API are never
// left open by default.
func resolveAPIToken(configured string) (token string, generated bool, err error) {
	if configured != "" {
		return configured, false, nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", false, fmt.Errorf("generating API token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), true, nil
}
