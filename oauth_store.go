package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/lib/pq"
)

var errInvalidRefresh = errors.New("invalid refresh token")

type oauthTokenStore struct{ db *sql.DB }

func openOAuthTokenStore(dsn string) (*oauthTokenStore, error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "postgres" || u.Hostname() == "" ||
		u.Query().Get("sslmode") != "verify-full" {
		return nil, errors.New("OAuth database must be a postgres URL with sslmode=verify-full")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, errors.New("invalid OAuth database configuration")
	}
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var exists bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM relay_oauth.tokens LIMIT 1)").Scan(&exists)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("OAuth database startup failed: %s", oauthDBFailure(err))
	}
	return &oauthTokenStore{db: db}, nil
}

// Only report allowlisted diagnostics. Driver errors can include configuration details.
func oauthDBFailure(err error) string {
	var pg *pq.Error
	var cert *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &pg):
		if pg.Code == "XX000" && (pg.Message == "Tenant or user not found" || pg.Message == "tenant or user not found") {
			return "pooler could not match the project or role"
		}
		return "PostgreSQL SQLSTATE " + string(pg.Code)
	case errors.As(err, &cert), errors.As(err, &authority), errors.As(err, &hostname):
		return "TLS certificate verification failed"
	case errors.As(err, &dns):
		return "database host lookup failed"
	case errors.Is(err, context.DeadlineExceeded):
		return "database connection timed out"
	case errors.As(err, &op):
		return "database network connection failed"
	default:
		return fmt.Sprintf("database driver error (%T)", err)
	}
}

func (s *oauthTokenStore) validAccess(ctx context.Context, key string, now time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var valid bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM relay_oauth.tokens WHERE token_hash=$1 AND kind='access' AND expires_at>$2
	)`, key, now).Scan(&valid)
	return valid, err
}

// The previous refresh token is consumed and the new pair saved in one
// transaction, so concurrent refreshes cannot both mint a replacement.
func (s *oauthTokenStore) issue(ctx context.Context, oldRefresh, access, refresh string, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if oldRefresh != "" {
		result, err := tx.ExecContext(ctx, `DELETE FROM relay_oauth.tokens
			WHERE token_hash=$1 AND kind='refresh' AND expires_at>$2`, oldRefresh, now)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errInvalidRefresh
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM relay_oauth.tokens WHERE expires_at<=$1`, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO relay_oauth.tokens(token_hash,kind,expires_at)
		VALUES ($1,'access',$2),($3,'refresh',$4)`,
		access, now.Add(time.Hour), refresh, now.Add(7*24*time.Hour)); err != nil {
		return err
	}
	return tx.Commit()
}
