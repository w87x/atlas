package db

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/gstack/gstack/pkg/common/config"
	"github.com/gstack/gstack/pkg/common/logx"
)

type DB struct {
	*sql.DB
}

// DSN normalizes a gstack/openstack style connection to a go mysql DSN.
// accepts: mysql://user:pass@tcp(host:port)/dbname or user:pass@tcp(host:port)/dbname
func DSN(conn string) (string, error) {
	s := conn
	s = strings.TrimPrefix(s, "mysql://")
	s = strings.TrimPrefix(s, "mysql+pymysql://")
	if !strings.Contains(s, "tcp(") && strings.Contains(s, "@") && strings.Contains(s, ":") {
		// sqlite/postgres unsupported; mysql raw DSN required
		return "", fmt.Errorf("unsupported database connection: %q", conn)
	}
	if strings.Contains(s, "://") {
		return "", fmt.Errorf("unsupported database connection: %q", conn)
	}
	v, err := url.ParseQuery(dsnParams(s))
	if err != nil {
		return "", err
	}
	_ = v
	return s, nil
}

func dsnParams(s string) string {
	if i := strings.Index(s, "?"); i >= 0 {
		return s[i+1:]
	}
	return ""
}

func Open(cfg *config.Config, service string) (*DB, error) {
	conn := cfg.Get("database", "connection", "mysql://gstack:gstack@tcp(127.0.0.1:3306)/"+service)
	dsn, err := DSN(conn)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(dsn, "parseTime") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + "parseTime=true&loc=UTC&charset=utf8mb4&multiStatements=true"
	}
	var handle *sql.DB
	var lastErr error
	for i := 0; i < 30; i++ {
		handle, lastErr = sql.Open("mysql", dsn)
		if lastErr == nil {
			lastErr = handle.Ping()
		}
		if lastErr == nil {
			break
		}
		time.Sleep(1 * time.Second)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("database %s unavailable: %w", service, lastErr)
	}
	handle.SetMaxOpenConns(64)
	logx.Info("database connected", "service", service)
	return &DB{DB: handle}, nil
}

// Migrate runs idempotent CREATE TABLE statements.
func (d *DB) Migrate(stmts []string) error {
	for _, s := range stmts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, err := d.Exec(s); err != nil {
			return fmt.Errorf("migrate failed: %w\nstatement: %s", err, s)
		}
	}
	return nil
}
