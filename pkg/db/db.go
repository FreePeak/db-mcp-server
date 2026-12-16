// Package db provides a unified interface for connecting to and interacting with
// multiple database types including MySQL, PostgreSQL, SQLite, and TimescaleDB.
// It implements common database operations with type-specific optimizations.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/FreePeak/db-mcp-server/pkg/logger"
	// Import database drivers
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	_ "github.com/sijms/go-ora/v2"
	_ "modernc.org/sqlite"
)

// Common database errors
var (
	ErrNotFound       = errors.New("record not found")
	ErrAlreadyExists  = errors.New("record already exists")
	ErrInvalidInput   = errors.New("invalid input")
	ErrNotImplemented = errors.New("not implemented")
	ErrNoDatabase     = errors.New("no database connection")
)

// PostgresSSLMode defines the SSL mode for PostgreSQL connections
type PostgresSSLMode string

// SSLMode constants for PostgreSQL
const (
	SSLDisable    PostgresSSLMode = "disable"
	SSLRequire    PostgresSSLMode = "require"
	SSLVerifyCA   PostgresSSLMode = "verify-ca"
	SSLVerifyFull PostgresSSLMode = "verify-full"
	SSLPrefer     PostgresSSLMode = "prefer"
)

// SQLiteJournalMode defines the journal mode for SQLite connections
type SQLiteJournalMode string

// SQLiteJournalMode constants
const (
	JournalDelete   SQLiteJournalMode = "DELETE"
	JournalTruncate SQLiteJournalMode = "TRUNCATE"
	JournalPersist  SQLiteJournalMode = "PERSIST"
	JournalWAL      SQLiteJournalMode = "WAL"
	JournalOff      SQLiteJournalMode = "OFF"
)

// Config represents database connection configuration
type Config struct {
	Type     string
	Host     string
	Port     int
	User     string
	Password string
	Name     string

	// Additional PostgreSQL specific options
	SSLMode            PostgresSSLMode
	SSLCert            string
	SSLKey             string
	SSLRootCert        string
	ApplicationName    string
	ConnectTimeout     int               // in seconds
	QueryTimeout       int               // in seconds, default is 30 seconds
	TargetSessionAttrs string            // for PostgreSQL 10+
	Options            map[string]string // Extra connection options

	// SQLite specific options
	DatabasePath     string            // Path to SQLite database file
	EncryptionKey    string            // Key for SQLCipher encryption
	ReadOnly         bool              // Open database in read-only mode
	CacheSize        int               // SQLite cache size (in pages)
	JournalMode      SQLiteJournalMode // Journal mode for SQLite
	UseModerncDriver bool              // Use modernc.org/sqlite driver instead of mattn/go-sqlite3

	// Result guardrails (all engines)
	MaxRows int // Maximum rows returned per query; 0 means unlimited

	// MaxQueryCost is the EXPLAIN cost ceiling for agent queries; 0 means off.
	MaxQueryCost float64

	// MaskPII enforces content-based PII masking on every query against this
	// database, regardless of per-request parameters.
	MaskPII bool

	// Result masking: output columns whose name matches a rule's pattern
	// are masked before results leave this process.
	MaskingRules []MaskingRule

	// Oracle specific options
	ServiceName     string // Oracle service name (preferred over SID)
	SID             string // Oracle SID (legacy)
	WalletLocation  string // Path to Oracle Cloud wallet
	TNSAdmin        string // Path to tnsnames.ora directory
	TNSEntry        string // TNS entry name from tnsnames.ora
	Edition         string // Oracle Edition-Based Redefinition
	Pooling         bool   // Enable connection pooling
	StandbySessions bool   // Allow connections to standby database
	NLSLang         string // NLS_LANG setting (e.g., "AMERICAN_AMERICA.AL32UTF8")

	// Connection pool settings
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// SetDefaults sets default values for the configuration if they are not set
func (c *Config) SetDefaults() {
	if c.MaxOpenConns == 0 {
		c.MaxOpenConns = 25
	}
	if c.MaxIdleConns == 0 {
		c.MaxIdleConns = 5
	}
	if c.ConnMaxLifetime == 0 {
		c.ConnMaxLifetime = 5 * time.Minute
	}
	if c.ConnMaxIdleTime == 0 {
		c.ConnMaxIdleTime = 5 * time.Minute
	}
	if c.Type == "postgres" && c.SSLMode == "" {
		c.SSLMode = SSLDisable
	}
	if c.Type == "oracle" {
		if c.Port == 0 {
			c.Port = 1521
		}
		// Default to service name if both service name and SID are empty
		if c.ServiceName == "" && c.SID == "" {
			c.ServiceName = c.Name
		}
		// Default NLS settings for UTF-8
		if c.NLSLang == "" {
			c.NLSLang = "AMERICAN_AMERICA.AL32UTF8"
		}
		// Oracle benefits from larger connection pool
		if c.MaxOpenConns == 25 {
			c.MaxOpenConns = 50
		}
		if c.MaxIdleConns == 5 {
			c.MaxIdleConns = 10
		}
		if c.ConnMaxLifetime == 5*time.Minute {
			c.ConnMaxLifetime = 30 * time.Minute
		}
	}
	if c.Type == "sqlite" {
		if c.CacheSize == 0 {
			c.CacheSize = 2000 // Default cache size
		}
		// For SQLite, use modernc driver by default (CGO-free)
		if c.DatabasePath == "" && c.Name != "" {
			c.DatabasePath = c.Name
		}
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 10 // Default 10 seconds
	}
	if c.QueryTimeout == 0 {
		c.QueryTimeout = 30 // Default 30 seconds
	}
}

// Database represents a generic database interface
type Database interface {
	// Core database operations
	Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(ctx context.Context, query string, args ...interface{}) *sql.Row
	Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error)

	// Transaction support
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
	// BeginReadOnly opens the transaction a read-only call runs in. release
	// must run once the transaction has been committed or rolled back.
	BeginReadOnly(ctx context.Context) (tx *sql.Tx, release func() error, err error)

	// Connection management
	Connect() error
	Close() error
	Ping(ctx context.Context) error

	// Metadata
	DriverName() string
	ConnectionString() string
	QueryTimeout() int
	IsReadOnly() bool
	MaxRows() int

	// DB object access (for specific DB operations)
	DB() *sql.DB
}

// database is the concrete implementation of the Database interface
type database struct {
	config     Config
	db         *sql.DB
	driverName string
	dsn        string
}

// pqValue renders a value for the lib/pq key=value connection string format.
// Values are left bare when safe; otherwise they are single-quoted with
// backslashes and single quotes escaped, as required by lib/pq's parser
// (see parseOpts in lib/pq conn.go). Bare values break on spaces (the value
// is truncated), quotes (misparsed or rejected) and backslashes (escape
// sequences), so passwords or paths containing them corrupt the DSN.
// See issue #106 for the Oracle variant of this bug class.
func pqValue(value string) string {
	if !strings.ContainsAny(value, " '\\") {
		return value
	}
	escaped := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value)
	return "'" + escaped + "'"
}

// buildPostgresConnStr builds a PostgreSQL connection string with all options
func buildPostgresConnStr(config Config) string {
	params := make([]string, 0)

	// Required parameters
	params = append(params, fmt.Sprintf("host=%s", pqValue(config.Host)))
	params = append(params, fmt.Sprintf("port=%d", config.Port))
	params = append(params, fmt.Sprintf("user=%s", pqValue(config.User)))

	if config.Password != "" {
		params = append(params, fmt.Sprintf("password=%s", pqValue(config.Password)))
	}

	if config.Name != "" {
		params = append(params, fmt.Sprintf("dbname=%s", pqValue(config.Name)))
	}

	// SSL configuration
	params = append(params, fmt.Sprintf("sslmode=%s", config.SSLMode))

	if config.SSLCert != "" {
		params = append(params, fmt.Sprintf("sslcert=%s", pqValue(config.SSLCert)))
	}

	if config.SSLKey != "" {
		params = append(params, fmt.Sprintf("sslkey=%s", pqValue(config.SSLKey)))
	}

	if config.SSLRootCert != "" {
		params = append(params, fmt.Sprintf("sslrootcert=%s", pqValue(config.SSLRootCert)))
	}

	// Connection timeout
	if config.ConnectTimeout > 0 {
		params = append(params, fmt.Sprintf("connect_timeout=%d", config.ConnectTimeout))
	}

	// Application name for better identification in pg_stat_activity
	if config.ApplicationName != "" {
		params = append(params, fmt.Sprintf("application_name=%s", url.QueryEscape(config.ApplicationName)))
	}

	// Target session attributes for load balancing and failover (PostgreSQL 10+)
	if config.TargetSessionAttrs != "" {
		params = append(params, fmt.Sprintf("target_session_attrs=%s", config.TargetSessionAttrs))
	}

	// Engine-level read-only enforcement: make every pooled connection
	// reject writes server-side, so guardrails hold even if an application-
	// layer check is bypassed. The read-only default is appended to the
	// operator's own options string (PostgreSQL accepts several -c flags), so
	// both apply. pqValue quotes the combined value for lib/pq, which does not
	// URL-decode key=value options.
	if config.ReadOnly {
		readOnlyOption := "-c default_transaction_read_only=on"
		if operatorOptions := config.Options["options"]; operatorOptions != "" {
			readOnlyOption = operatorOptions + " " + readOnlyOption
		}
		params = append(params, fmt.Sprintf("options=%s", pqValue(readOnlyOption)))
	}

	// Add any additional options from the map; under read-only, "options" was
	// already emitted above.
	if config.Options != nil {
		for key, value := range config.Options {
			if key == "options" && config.ReadOnly {
				continue
			}
			params = append(params, fmt.Sprintf("%s=%s", key, url.QueryEscape(value)))
		}
	}

	return strings.Join(params, " ")
}

// oracleUserInfo returns the "user:password" userinfo section of an Oracle DSN,
// percent-encoding both parts so special characters (for example '#' in a
// password, see issue #106) cannot corrupt the URL that go-ora parses.
func oracleUserInfo(user, password string) string {
	return url.UserPassword(user, password).String()
}

// buildOracleConnStr builds an Oracle connection string from the config
func buildOracleConnStr(config Config) string {
	// Priority 1: TNS Entry (tnsnames.ora)
	if config.TNSEntry != "" && config.TNSAdmin != "" {
		// Use TNS alias with admin directory
		connStr := fmt.Sprintf("oracle://%s@%s",
			oracleUserInfo(config.User, config.Password),
			config.TNSEntry)

		connStr += fmt.Sprintf("?tns admin=%s", config.TNSAdmin)

		return addOracleOptions(connStr, config)
	}

	// Priority 2: Oracle Cloud Wallet
	if config.WalletLocation != "" {
		// For Oracle Cloud Autonomous Database
		serviceName := config.ServiceName
		if serviceName == "" {
			serviceName = config.Name
		}

		connStr := fmt.Sprintf("oracle://%s@%s",
			oracleUserInfo(config.User, config.Password),
			serviceName)

		connStr += fmt.Sprintf("?wallet location=%s", config.WalletLocation)

		return addOracleOptions(connStr, config)
	}

	// Priority 3: Standard Connection (host:port/service)
	host := config.Host
	port := config.Port
	if port == 0 {
		port = 1521
	}

	// Prefer service name over SID
	databaseIdentifier := config.ServiceName
	if databaseIdentifier == "" && config.SID != "" {
		databaseIdentifier = config.SID
	} else if databaseIdentifier == "" {
		databaseIdentifier = config.Name
	}

	// EZ Connect format: oracle://user:password@host:port/service_name
	connStr := fmt.Sprintf("oracle://%s@%s:%d/%s",
		oracleUserInfo(config.User, config.Password),
		host,
		port,
		databaseIdentifier)

	return addOracleOptions(connStr, config)
}

// addOracleOptions adds optional parameters to Oracle connection string
func addOracleOptions(connStr string, config Config) string {
	params := make(map[string]string)

	// Connection timeout (in seconds)
	if config.ConnectTimeout > 0 {
		params["timeout"] = fmt.Sprintf("%d", config.ConnectTimeout)
	}

	// NLS Language settings
	// Disabled: Oracle XE in Docker doesn't support NLS_LANG parameter
	// if config.NLSLang != "" {
	// 	params["language"] = config.NLSLang
	// }

	// Edition-based redefinition
	if config.Edition != "" {
		params["edition"] = config.Edition
	}

	// Connection pooling
	if config.Pooling {
		params["pooling"] = "true"
	}

	// Standby database support (read-only)
	if config.StandbySessions {
		params["standby"] = "true"
	}

	// Additional custom options (excluding those already handled)
	excludedOptions := map[string]bool{
		"service_name":     true,
		"sid":              true,
		"wallet_location":  true,
		"tns_admin":        true,
		"tns_entry":        true,
		"edition":          true,
		"pooling":          true,
		"standby_sessions": true,
		"nls_lang":         true,
	}
	for key, value := range config.Options {
		if !excludedOptions[key] {
			params[key] = value
		}
	}

	// Append parameters
	if len(params) > 0 {
		separator := "?"
		if strings.Contains(connStr, "?") {
			separator = "&"
		}

		var paramPairs []string
		for key, value := range params {
			paramPairs = append(paramPairs, fmt.Sprintf("%s=%s", key, value))
		}

		connStr += separator + strings.Join(paramPairs, "&")
	}

	return connStr
}

// useModerncSQLite reports whether the pure-Go modernc.org/sqlite driver is
// used. SQLCipher (an encryption key) needs mattn/go-sqlite3.
func useModerncSQLite(config Config) bool {
	return config.UseModerncDriver || config.EncryptionKey == ""
}

// buildSQLiteConnStr builds a SQLite connection string with all options
func buildSQLiteConnStr(config Config) string {
	// Validate and clean the database path
	dbPath := config.DatabasePath
	if dbPath == "" {
		dbPath = config.Name
	}

	// Handle special SQLite paths
	if dbPath == ":memory:" {
		return ":memory:"
	}

	// Clean the path
	dbPath = filepath.Clean(dbPath)

	// Build query parameters
	params := make(url.Values)

	// Read-only mode
	if config.ReadOnly {
		params.Set("mode", "ro")
	} else {
		params.Set("mode", "rwc")
	}

	// Cache size
	if config.CacheSize > 0 {
		params.Set("cache", "shared")
		// Cache size will be set via PRAGMA after connection
	}

	// Foreign key constraints. modernc.org/sqlite only reads _pragma=name(value)
	// from the DSN; mattn/go-sqlite3 wants a boolean.
	if useModerncSQLite(config) {
		params.Add("_pragma", "foreign_keys(1)")
	} else {
		params.Set("_foreign_keys", "1")
	}

	// Journal mode is opt-in: unset keeps the file's own mode. A journaling
	// pragma is a write, so a mode=ro open never sends one (modernc v1.64+
	// fails the open with SQLITE_READONLY).
	if config.JournalMode != "" && !config.ReadOnly {
		if useModerncSQLite(config) {
			params.Add("_pragma", fmt.Sprintf("journal_mode(%s)", config.JournalMode))
		} else {
			params.Set("_journal_mode", string(config.JournalMode))
		}
	}

	// SQLCipher encryption key
	if config.EncryptionKey != "" {
		params.Set("_pragma_key", config.EncryptionKey)
		// Set cipher page size for SQLCipher compatibility
		params.Set("_cipher_page_size", "4096")
	}

	// Additional options
	if config.Options != nil {
		for key, value := range config.Options {
			// _pragma can repeat; a user's busy_timeout must not drop foreign_keys
			if key == "_pragma" {
				params.Add(key, value)
				continue
			}
			params.Set(key, value)
		}
	}

	// Build the final connection string
	connStr := fmt.Sprintf("file:%s", dbPath)
	if len(params) > 0 {
		connStr += "?" + params.Encode()
	}

	return connStr
}

// buildMySQLConnStr builds the go-sql-driver DSN, including engine-level
// read-only enforcement via the transaction_read_only system variable.
func buildMySQLConnStr(config Config) string {
	mysqlParams := []string{"parseTime=true"}
	if config.ConnectTimeout > 0 {
		mysqlParams = append(mysqlParams, fmt.Sprintf("timeout=%ds", config.ConnectTimeout))
		mysqlParams = append(mysqlParams, fmt.Sprintf("readTimeout=%ds", config.QueryTimeout))
		mysqlParams = append(mysqlParams, fmt.Sprintf("writeTimeout=%ds", config.QueryTimeout))
	}
	// Engine-level read-only enforcement: go-sql-driver applies unknown
	// DSN parameters as system variables on every new pooled connection,
	// so writes are rejected server-side even if application-layer
	// checks are bypassed.
	if config.ReadOnly {
		mysqlParams = append(mysqlParams, "transaction_read_only=1")
	}
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?%s",
		config.User, config.Password, config.Host, config.Port, config.Name,
		strings.Join(mysqlParams, "&"))
}

// NewDatabase creates a new database connection based on the provided configuration
func NewDatabase(config Config) (Database, error) {
	// Set default values for the configuration
	config.SetDefaults()

	var dsn string
	var driverName string

	// Create DSN string based on database type
	switch config.Type {
	case "mysql":
		driverName = "mysql"
		dsn = buildMySQLConnStr(config)
	case "postgres":
		driverName = "postgres"
		dsn = buildPostgresConnStr(config)
	case "oracle":
		driverName = "oracle"
		dsn = buildOracleConnStr(config)
	case "sqlite":
		// Choose driver based on configuration
		if useModerncSQLite(config) {
			driverName = "sqlite"
		} else {
			// Use mattn/go-sqlite3 driver for SQLCipher
			driverName = "sqlite3"
		}
		dsn = buildSQLiteConnStr(config)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", config.Type)
	}

	return &database{
		config:     config,
		driverName: driverName,
		dsn:        dsn,
	}, nil
}

// Connect establishes a connection to the database
func (d *database) Connect() error {
	var db *sql.DB
	var err error
	if d.config.Type == "oracle" && d.config.ReadOnly {
		// go-ora has no DSN-level read-only switch, so engine-level
		// enforcement happens per pooled session via a wrapped connector.
		db = sql.OpenDB(newReadOnlySessionConnector(d.dsn))
	} else {
		db, err = sql.Open(d.driverName, d.dsn)
		if err != nil {
			return fmt.Errorf("failed to open database connection: %w", err)
		}
	}

	// Configure connection pool
	db.SetMaxOpenConns(d.config.MaxOpenConns)
	db.SetMaxIdleConns(d.config.MaxIdleConns)
	db.SetConnMaxLifetime(d.config.ConnMaxLifetime)
	db.SetConnMaxIdleTime(d.config.ConnMaxIdleTime)

	// Verify connection is working
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		closeErr := db.Close()
		if closeErr != nil {
			logger.Error("Error closing database connection: %v", closeErr)
		}
		return fmt.Errorf("failed to ping database: %w", err)
	}

	d.db = db

	// SQLite-specific initialization
	if d.config.Type == "sqlite" {
		// Set cache size if specified
		if d.config.CacheSize > 0 {
			_, err := db.Exec(fmt.Sprintf("PRAGMA cache_size = %d", d.config.CacheSize))
			if err != nil {
				logger.Warn("Failed to set SQLite cache size: %v", err)
			}
		}

		// Additional SQLite optimizations
		pragmas := []string{
			"PRAGMA synchronous = NORMAL",
			"PRAGMA temp_store = MEMORY",
			"PRAGMA mmap_size = 268435456", // 256MB
		}

		for _, pragma := range pragmas {
			_, err := db.Exec(pragma)
			if err != nil {
				logger.Warn("Failed to execute SQLite pragma '%s': %v", pragma, err)
			}
		}
	}

	// Log connection info
	switch d.config.Type {
	case "sqlite":
		dbPath := d.config.DatabasePath
		if dbPath == "" {
			dbPath = d.config.Name
		}
		if dbPath == ":memory:" {
			logger.Info("Connected to %s in-memory database", d.config.Type)
		} else {
			logger.Info("Connected to %s database at %s", d.config.Type, dbPath)
		}
	case "oracle":
		if d.config.WalletLocation != "" {
			logger.Info("Connected to Oracle Cloud database (wallet auth)")
		} else if d.config.TNSEntry != "" {
			logger.Info("Connected to Oracle database via TNS: %s", d.config.TNSEntry)
		} else {
			logger.Info("Connected to Oracle database at %s:%d/%s", d.config.Host, d.config.Port, d.config.Name)
		}
	default:
		logger.Info("Connected to %s database at %s:%d/%s", d.config.Type, d.config.Host, d.config.Port, d.config.Name)
	}

	return nil
}

// Close closes the database connection
func (d *database) Close() error {
	if d.db == nil {
		return nil
	}
	if err := d.db.Close(); err != nil {
		logger.Error("Error closing database connection: %v", err)
		return err
	}
	return nil
}

// Ping checks if the database connection is still alive
func (d *database) Ping(ctx context.Context) error {
	if d.db == nil {
		return ErrNoDatabase
	}
	return d.db.PingContext(ctx)
}

// Query executes a query that returns rows
func (d *database) Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	if d.db == nil {
		return nil, ErrNoDatabase
	}
	return d.db.QueryContext(ctx, query, args...)
}

// QueryRow executes a query that is expected to return at most one row
func (d *database) QueryRow(ctx context.Context, query string, args ...interface{}) *sql.Row {
	if d.db == nil {
		return nil
	}
	return d.db.QueryRowContext(ctx, query, args...)
}

// Exec executes a query without returning any rows
func (d *database) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	if d.db == nil {
		return nil, ErrNoDatabase
	}
	return d.db.ExecContext(ctx, query, args...)
}

// BeginTx starts a transaction
func (d *database) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if d.db == nil {
		return nil, ErrNoDatabase
	}
	return d.db.BeginTx(ctx, opts)
}

// DB returns the underlying database connection
func (d *database) DB() *sql.DB {
	return d.db
}

// DriverName returns the name of the database driver
func (d *database) DriverName() string {
	return d.driverName
}

// ConnectionString returns the database connection string with password masked
func (d *database) ConnectionString() string {
	// Return masked DSN (hide password)
	switch d.config.Type {
	case "mysql":
		masked := fmt.Sprintf("%s:***@tcp(%s:%d)/%s",
			d.config.User, d.config.Host, d.config.Port, d.config.Name)
		if d.config.ConnectTimeout > 0 {
			masked += fmt.Sprintf("?timeout=%ds&readTimeout=%ds&writeTimeout=%ds",
				d.config.ConnectTimeout, d.config.QueryTimeout, d.config.QueryTimeout)
		}
		return masked
	case "postgres":
		// Create a sanitized version of the connection string
		params := make([]string, 0)

		params = append(params, fmt.Sprintf("host=%s", d.config.Host))
		params = append(params, fmt.Sprintf("port=%d", d.config.Port))
		params = append(params, fmt.Sprintf("user=%s", d.config.User))
		params = append(params, "password=***")
		params = append(params, fmt.Sprintf("dbname=%s", d.config.Name))

		if string(d.config.SSLMode) != "" {
			params = append(params, fmt.Sprintf("sslmode=%s", d.config.SSLMode))
		}

		if d.config.ApplicationName != "" {
			params = append(params, fmt.Sprintf("application_name=%s", d.config.ApplicationName))
		}

		return strings.Join(params, " ")
	case "oracle":
		// Mask Oracle connection string
		if d.config.WalletLocation != "" {
			serviceName := d.config.ServiceName
			if serviceName == "" {
				serviceName = d.config.Name
			}
			return fmt.Sprintf("oracle://%s:***@%s (wallet: %s)",
				d.config.User, serviceName, d.config.WalletLocation)
		}
		if d.config.TNSEntry != "" {
			return fmt.Sprintf("oracle://%s:***@%s (TNS)",
				d.config.User, d.config.TNSEntry)
		}
		return fmt.Sprintf("oracle://%s:***@%s:%d/%s",
			d.config.User, d.config.Host, d.config.Port, d.config.Name)
	case "sqlite":
		dbPath := d.config.DatabasePath
		if dbPath == "" {
			dbPath = d.config.Name
		}
		if dbPath == ":memory:" {
			return "SQLite in-memory database"
		}

		// Mask encryption key if present
		if d.config.EncryptionKey != "" {
			return fmt.Sprintf("SQLite database: %s (encrypted)", dbPath)
		}
		return fmt.Sprintf("SQLite database: %s", dbPath)
	default:
		return "unknown"
	}
}

// QueryTimeout returns the configured query timeout in seconds
func (d *database) QueryTimeout() int {
	return d.config.QueryTimeout
}

// IsReadOnly reports whether the connection was opened with read-only mode.
// For SQLite, this honors the database file mode; for MySQL/Postgres/Oracle
// the read_only flag is enforced at the application layer (see the use case
// ExecuteStatement guard) so that the same Database instance can be reused.
func (d *database) IsReadOnly() bool {
	return d.config.ReadOnly
}

// MaxRows returns the configured query row limit. Zero means unlimited.
func (d *database) MaxRows() int {
	return d.config.MaxRows
}

// MaskingRules returns the configured result-masking rules for this
// database. Empty means no masking is applied.
func (d *database) MaskingRules() []MaskingRule {
	return d.config.MaskingRules
}

// MaxQueryCost returns the EXPLAIN cost ceiling for agent queries. Zero means off.
func (d *database) MaxQueryCost() float64 {
	return d.config.MaxQueryCost
}

// SupportsQueryCost reports whether max_query_cost can be enforced for an
// engine type. Only PostgreSQL (and TimescaleDB) and MySQL expose a planner
// cost in EXPLAIN output.
func SupportsQueryCost(dbType string) bool {
	switch dbType {
	case "postgres", "timescale", "timescaledb", "mysql":
		return true
	}
	return false
}

// MaskPII reports whether content-based PII masking is enforced for this
// database. True means query results are masked whatever the caller asks for.
func (d *database) MaskPII() bool {
	return d.config.MaskPII
}
