package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/enterprise"
)

func redisOptions() (redis.Options, error) {
	opts := redis.Options{
		Addr: os.Getenv("REDIS_URL"), Username: os.Getenv("REDIS_USER"), Password: os.Getenv("REDIS_PASSWORD"),
		DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second,
	}
	host, port, err := net.SplitHostPort(opts.Addr)
	n, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || host == "" || strings.ContainsAny(host, "@/?# \r\n") || n == 0 || os.Getenv("REDIS_SOCKET_TYPE") != "tcp" {
		return opts, errors.New("Redis requires a TCP host:port")
	}
	db, err := strconv.ParseUint(os.Getenv("REDIS_DB"), 10, 31)
	if err != nil {
		return opts, errors.New("invalid Redis DB")
	}
	opts.DB = int(db)
	if path := os.Getenv("REDIS_CA_CERT"); path != "" {
		pem, err := os.ReadFile(path)
		ca := x509.NewCertPool()
		if err != nil || !ca.AppendCertsFromPEM(pem) {
			return opts, errors.New("invalid Redis CA")
		}
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca, ServerName: host}
	}
	return opts, nil
}

// RunRateLimiter is a separate process with its own service account.
func RunRateLimiter(ctx context.Context) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	op := enterprise.Operator{Client: client, Namespace: os.Getenv("POD_NAMESPACE")}
	opts, err := redisOptions()
	if err != nil {
		return err
	}
	server := rls.New(opts)
	defer server.Close()
	key, err := os.ReadFile("/etc/rls/signing-key")
	if err != nil || len(key) < 32 || op.Namespace == "" {
		return errors.New("missing rate limiter identity")
	}
	cert, err := tls.LoadX509KeyPair("/etc/rls/tls.crt", "/etc/rls/tls.key")
	if err != nil {
		return err
	}
	listen := func(variable string) (net.Listener, error) {
		port, err := strconv.ParseUint(os.Getenv(variable), 10, 16)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("invalid %s", variable)
		}
		return net.Listen("tcp", fmt.Sprintf(":%d", port))
	}
	rpc, err := listen("RL_PORT_GRPC")
	if err != nil {
		return err
	}
	defer rpc.Close()
	health, err := listen("READY_PORT_HTTP")
	if err != nil {
		return err
	}
	defer health.Close()
	return serveRateLimiter(ctx, op, rls.Authorized{Server: server, Key: key}, cert, rpc, health)
}

func serveRateLimiter(ctx context.Context, op enterprise.Operator, service rls.Authorized, cert tls.Certificate, rpc, health net.Listener) error {
	group, ctx := errgroup.WithContext(ctx)
	grpcServer := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
	})), grpc.MaxRecvMsgSize(1<<20))
	v3.RegisterRateLimitServiceServer(grpcServer, service)
	var ready atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	httpServer := http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	group.Go(func() error { return op.RunRateLimitConfigs(ctx, service.Replace, func() { ready.Store(true) }) })
	group.Go(func() error { return grpcServer.Serve(rpc) })
	group.Go(func() error { return httpServer.Serve(health) })
	group.Go(func() error {
		<-ctx.Done()
		grpcServer.Stop()
		return httpServer.Close()
	})
	return group.Wait()
}
