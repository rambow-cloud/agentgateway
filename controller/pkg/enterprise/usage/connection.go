// Package usage reads budget telemetry for the authenticated management API.
package usage

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io/fs"
	"net"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// Open reads the mounted Secret, never a DSN supplied by the browser.
// Connections are lazy so an unavailable telemetry store cannot block login.
func Open(secret fs.FS, open, idle int) (*sql.DB, error) {
	if open < 1 || idle < 0 || idle > open {
		return nil, errors.New("invalid ClickHouse pool limits")
	}
	read := func(key string) (string, error) {
		raw, err := fs.ReadFile(secret, key)
		if err != nil && (key == "tls" || key == "ca.crt") && errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", errors.New("cannot read ClickHouse secret key " + key)
		}
		return string(raw), nil
	}
	values := map[string]string{}
	for _, k := range []string{"address", "port", "database", "username", "password", "tls", "ca.crt"} {
		v, err := read(k)
		if err != nil {
			return nil, err
		}
		values[k] = v
	}
	host := values["address"]
	port, err := strconv.ParseUint(values["port"], 10, 16)
	if err != nil || port == 0 || host == "" || values["database"] == "" || values["username"] == "" {
		return nil, errors.New("invalid ClickHouse settings")
	}
	opts := &clickhouse.Options{
		Addr:        []string{net.JoinHostPort(host, values["port"])},
		Auth:        clickhouse.Auth{Database: values["database"], Username: values["username"], Password: values["password"]},
		DialTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
	}
	switch values["tls"] {
	case "true":
		opts.TLS = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		if ca := values["ca.crt"]; ca != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(ca)) {
				return nil, errors.New("invalid ClickHouse CA bundle")
			}
			opts.TLS.RootCAs = pool
		}
	case "", "false":
		if values["ca.crt"] != "" {
			return nil, errors.New("ClickHouse CA requires TLS")
		}
	default:
		return nil, errors.New("invalid ClickHouse TLS setting")
	}
	db := clickhouse.OpenDB(opts)
	db.SetMaxOpenConns(open)
	db.SetMaxIdleConns(idle)
	return db, nil
}
