package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/tursodatabase/libsql-client-go/libsql"
)

const tursoLogTimeout = 4 * time.Second

func withTursoLogTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

type tursoLogConnector struct {
	driver.Connector
	timeout time.Duration
}

func (connector tursoLogConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := withTursoLogTimeout(ctx, connector.timeout)
	defer cancel()
	conn, err := connector.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return tursoLogConn{conn, connector.timeout}, nil
}

type tursoLogConn struct {
	driver.Conn
	timeout time.Duration
}

func (conn tursoLogConn) Prepare(query string) (driver.Stmt, error) {
	return conn.PrepareContext(context.Background(), query)
}

func (conn tursoLogConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := conn.Conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return tursoLogStmt{stmt, conn.timeout}, nil
}

func (conn tursoLogConn) Begin() (driver.Tx, error) {
	return conn.BeginTx(context.Background(), driver.TxOptions{})
}

func (conn tursoLogConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := conn.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	execer, _ := conn.Conn.(driver.ExecerContext)
	return tursoLogTx{tx, execer, conn.timeout}, nil
}

func (conn tursoLogConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := conn.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
	defer cancel()
	return execer.ExecContext(ctx, query, args)
}

func (conn tursoLogConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := conn.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
	defer cancel()
	return queryer.QueryContext(ctx, query, args)
}

func (conn tursoLogConn) Ping(ctx context.Context) error {
	ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
	defer cancel()
	switch pinger := conn.Conn.(type) {
	case driver.Pinger:
		return pinger.Ping(ctx)
	case interface{ PingContext(context.Context) error }:
		return pinger.PingContext(ctx)
	}
	return nil
}

func (conn tursoLogConn) ResetSession(ctx context.Context) error {
	if resetter, ok := conn.Conn.(driver.SessionResetter); ok {
		ctx, cancel := withTursoLogTimeout(ctx, conn.timeout)
		defer cancel()
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (conn tursoLogConn) IsValid() bool {
	if validator, ok := conn.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

func (conn tursoLogConn) CheckNamedValue(arg *driver.NamedValue) error {
	if checker, ok := conn.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(arg)
	}
	return driver.ErrSkip
}

type tursoLogStmt struct {
	driver.Stmt
	timeout time.Duration
}

func (stmt tursoLogStmt) Exec(args []driver.Value) (driver.Result, error) {
	return stmt.ExecContext(context.Background(), tursoLogNamedValues(args))
}

func (stmt tursoLogStmt) Query(args []driver.Value) (driver.Rows, error) {
	return stmt.QueryContext(context.Background(), tursoLogNamedValues(args))
}

func (stmt tursoLogStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if execer, ok := stmt.Stmt.(driver.StmtExecContext); ok {
		ctx, cancel := withTursoLogTimeout(ctx, stmt.timeout)
		defer cancel()
		return execer.ExecContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (stmt tursoLogStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if queryer, ok := stmt.Stmt.(driver.StmtQueryContext); ok {
		ctx, cancel := withTursoLogTimeout(ctx, stmt.timeout)
		defer cancel()
		return queryer.QueryContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (stmt tursoLogStmt) CheckNamedValue(arg *driver.NamedValue) error {
	if checker, ok := stmt.Stmt.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(arg)
	}
	return driver.ErrSkip
}

func tursoLogNamedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for index, arg := range args {
		named[index] = driver.NamedValue{Ordinal: index + 1, Value: arg}
	}
	return named
}

type tursoLogTx struct {
	driver.Tx
	execer  driver.ExecerContext
	timeout time.Duration
}

func (tx tursoLogTx) Commit() error {
	return tx.finish("COMMIT", tx.Tx.Commit)
}

func (tx tursoLogTx) Rollback() error {
	return tx.finish("ROLLBACK", tx.Tx.Rollback)
}

func (tx tursoLogTx) finish(query string, fallback func() error) error {
	if tx.execer == nil {
		return fallback()
	}
	ctx, cancel := context.WithTimeout(context.Background(), tx.timeout)
	defer cancel()
	_, err := tx.execer.ExecContext(ctx, query, nil)
	return err
}

func setMySQLLogTimeouts(config *mysql.Config, specified map[string]bool) {
	const timeout = 5 * time.Second
	if !specified["timeout"] {
		config.Timeout = timeout
	}
	if !specified["readTimeout"] {
		config.ReadTimeout = timeout
	}
	if !specified["writeTimeout"] {
		config.WriteTimeout = timeout
	}
}

func OpenLogTarget(ctx context.Context, dialect Dialect, dsn, token string) (*sql.DB, error) {
	var db *sql.DB
	var err error
	switch dialect {
	case DialectSQLite:
		db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: dsn, RawQuery: "_pragma=busy_timeout%281000%29"}).String())
	case DialectPostgres:
		if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
			return nil, errors.New("invalid PostgreSQL connection string")
		}
		db, err = sql.Open(postgresQMarkDriverName, dsn)
	case DialectMySQL:
		var target string
		target, err = mysqlDSNForTarget(dsn, false)
		if err == nil {
			db, err = sql.Open("mysql", target)
		}
	case DialectTurso:
		address, err := url.Parse(dsn)
		if err != nil || address.Hostname() == "" || (address.Scheme != "libsql" && address.Scheme != "https" && address.Scheme != "http") {
			return nil, errors.New("invalid Turso address: expected a libsql, https or http URL")
		}
		var options []libsql.Option
		if token != "" {
			options = append(options, libsql.WithAuthToken(token))
		}
		connector, err := libsql.NewConnector(dsn, options...)
		if err != nil {
			return nil, errors.New("invalid libSQL connection settings")
		}
		db = sql.OpenDB(tursoLogConnector{connector, tursoLogTimeout})
	default:
		return nil, errors.New("unsupported log database driver")
	}
	if err != nil {
		return nil, errors.New("invalid database connection settings")
	}
	db.SetMaxOpenConns(2)
	if dialect == DialectSQLite || dialect == DialectTurso {
		db.SetMaxOpenConns(1)
	}
	if dialect == DialectTurso {
		db.SetMaxIdleConns(0)
		db.SetConnMaxLifetime(time.Nanosecond)
	}
	if err = db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errors.New("log database connection failed")
	}
	return db, nil
}
