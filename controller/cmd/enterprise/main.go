// Run the reconciler or the optional UI backend with separate service accounts.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/agentgateway/agentgateway/controller/pkg/enterprise"
	"github.com/agentgateway/agentgateway/controller/pkg/enterprise/usage"
)

func main() {
	ns := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "managed namespace")
	audience := flag.String("audience", enterprise.Group, "Kubernetes TokenReview audience")
	tls := flag.String("tls-dir", "", "directory containing tls.crt and tls.key for external HTTPS")
	ui := flag.String("ui-dir", "", "serve the shared UI and API instead of reconciling")
	costs := flag.Bool("cost-management", false, "enable budgets and virtual keys in the UI")
	playground := flag.String("playground-origin", "", "public HTTPS gateway origin for Playground requests")
	budgets := flag.Bool("budget-controller", false, "watch native budget attachments across namespaces")
	roles := flag.Bool("role-controller", false, "validate cluster traffic roles against the control plane dimensions")
	open := flag.Int("clickhouse-max-open", 32, "maximum open ClickHouse connections")
	idle := flag.Int("clickhouse-max-idle", 16, "maximum idle ClickHouse connections")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *ns, *audience, *tls, *ui, *playground, *costs, *budgets, *roles, *open, *idle); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("enterprise operator stopped", "error", err)
		os.Exit(1)
	}
}
func run(ctx context.Context, ns, audience, tls, ui, playground string, costs, budgets, roles bool, open, idle int) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	// A dashboard can request several inventories at once. Keep an aggregate
	// limit across all UI requests, independent of the controller client.
	if ui != "" {
		cfg.QPS, cfg.Burst = 50, 100
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	operator := enterprise.Operator{Client: client, Namespace: ns}
	if roles {
		if ui != "" || budgets {
			return errors.New("traffic role controller requires its own service account")
		}
		return operator.RunRoleController(ctx)
	}
	if budgets {
		if ui != "" {
			return errors.New("budget controller requires its own service account")
		}
		return operator.RunBudgetController(ctx)
	}
	if ui == "" {
		return operator.Run(ctx)
	}
	if tls == "" {
		return errors.New("UI requires --tls-dir")
	}
	reviews, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	identity, err := enterprise.LoadIdentity(ctx, reviews, ns)
	if err != nil {
		return err
	}
	if err := identity.StartPolicyWatches(ctx, operator); err != nil {
		return err
	}
	var directory *pgxpool.Pool
	if dsn := os.Getenv("AGW_DIRECTORY_URL"); dsn != "" {
		if identity == nil {
			return errors.New("shared directory requires OIDC")
		}
		directory, err = enterprise.OpenDirectory(ctx, dsn)
		if err != nil {
			return err
		}
		defer directory.Close()
	}
	var telemetry *sql.DB
	if identity != nil && costs {
		const path = "/etc/clickhouse-config"
		if _, err := os.Stat(path); err == nil {
			telemetry, err = usage.Open(os.DirFS(path), open, idle)
			if err != nil {
				return err
			}
			defer telemetry.Close()
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	writes, configured := os.LookupEnv("AGENTGATEWAY_COST_WRITES_ENABLED")
	api := enterprise.API{
		Operator: operator, Reviews: reviews, Identity: identity, Directory: directory, Usage: telemetry, Audience: audience, Playground: playground,
		CostManagement: costs, DisableCostWrites: configured && writes != "true",
	}
	if dsn := os.Getenv("AGW_MAPPING_URL"); dsn != "" {
		api.Mappings, err = enterprise.OpenDirectory(ctx, dsn)
		if err != nil {
			return err
		}
		defer api.Mappings.Close()
		if err := api.StartMappingObserver(ctx); err != nil {
			return err
		}
	}
	handler, err := enterprise.NewUI(os.DirFS(ui), api)
	if err != nil {
		return err
	}
	server := &http.Server{Addr: ":8443", Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 110 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 32768}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS(tls+"/tls.crt", tls+"/tls.key") }()
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	case err := <-done:
		return err
	}
}
