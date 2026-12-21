// The optional management server never receives a privileged browser cookie.
// Expose it over TLS, or keep it on loopback behind a trusted TLS proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/agentgateway/agentgateway/controller/pkg/enterprise"
)

func main() {
	ns := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "managed namespace")
	audience := flag.String("audience", enterprise.Group, "Kubernetes TokenReview audience")
	tls := flag.String("tls-dir", "", "directory containing tls.crt and tls.key for external HTTPS")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *ns, *audience, *tls); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("enterprise operator stopped", "error", err)
		os.Exit(1)
	}
}
func run(ctx context.Context, ns, audience, tls string) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	reviews, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	operator := enterprise.Operator{Client: client, Namespace: ns}
	handler := enterprise.API{Operator: operator, Reviews: reviews, Audience: audience}
	server := &http.Server{Addr: "127.0.0.1:8080", Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 32768}
	done := make(chan error, 2)
	go func() { done <- operator.Run(ctx) }()
	go func() {
		if tls == "" {
			done <- server.ListenAndServe()
			return
		}
		server.Addr = ":8443"
		done <- server.ListenAndServeTLS(tls+"/tls.crt", tls+"/tls.key")
	}()
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	case err := <-done:
		return err
	}
}
