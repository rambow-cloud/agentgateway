package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Directory access uses the verified OIDC identity, independent of the
// configurable display name or group-to-management-role mapping.
type directoryActor struct {
	issuer, sub string
	issuedAt    int64
}

func (a API) directory(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if a.Directory == nil {
		http.Error(w, "Directory disabled", http.StatusNotFound)
		return
	}
	if a.caller.actor.issuer == "" || a.caller.actor.sub == "" {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	bad := func() { http.Error(w, "Invalid directory filter", http.StatusBadRequest) }
	if err != nil {
		bad()
		return
	}
	limit, offset := int64(25), int64(0)
	for k, v := range q {
		if len(v) != 1 || len(v[0]) > 256 || strings.ContainsRune(v[0], 0) {
			bad()
			return
		}
		switch k {
		case "kind", "organization", "id", "q":
		case "limit":
			limit, err = strconv.ParseInt(v[0], 10, 32)
		case "offset":
			offset, err = strconv.ParseInt(v[0], 10, 32)
		default:
			bad()
			return
		}
		if err != nil {
			bad()
			return
		}
	}
	kind := q.Get("kind")
	if (kind != "organizations" && kind != "workspaces" && kind != "members") || limit < 1 || limit > 100 || offset < 0 {
		bad()
		return
	}
	var page []byte
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = a.Directory.QueryRow(ctx,
		"SELECT agw_directory_session_page(current_schema(),$1,$2,$3,$4,$5,$6,$7,$8,$9)",
		a.caller.actor.issuer, a.caller.actor.sub, kind, q.Get("organization"), q.Get("id"), q.Get("q"), limit, offset, a.caller.actor.issuedAt).Scan(&page)
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &pg) && pg.SQLState() == "42883":
		http.Error(w, "Directory disabled", http.StatusNotFound)
	case err != nil:
		http.Error(w, "Directory unavailable", http.StatusServiceUnavailable)
	case page == nil:
		http.Error(w, "Access denied", http.StatusForbidden)
	default:
		respond(w, json.RawMessage(page))
	}
}

func OpenDirectory(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid directory connection settings")
	}
	if cfg.ConnConfig.ConnectTimeout <= 0 || cfg.ConnConfig.ConnectTimeout > 3*time.Second {
		cfg.ConnConfig.ConnectTimeout = 3 * time.Second
	}
	cfg.MaxConns = 5
	return pgxpool.NewWithConfig(ctx, cfg)
}
