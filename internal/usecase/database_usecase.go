// Package usecase provides business logic for database operations and queries.
package usecase

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/FreePeak/db-mcp-server/internal/domain"
	"github.com/FreePeak/db-mcp-server/internal/logger"
	"github.com/FreePeak/db-mcp-server/pkg/db"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
)

// TODO: Improve error handling with custom error types and better error messages
// TODO: Add extensive unit tests for all business logic
// TODO: Consider implementing domain events for better decoupling
// TODO: Add request validation layer before processing in usecases
// TODO: Implement proper context propagation and timeout handling

// QueryFactory provides database-specific queries
type QueryFactory interface {
	GetTablesQueries() []string
}

// PostgresQueryFactory creates queries for PostgreSQL
type PostgresQueryFactory struct{}

// GetTablesQueries returns table queries for PostgreSQL
func (f *PostgresQueryFactory) GetTablesQueries() []string {
	return []string{
		// Primary PostgreSQL query using pg_catalog (most reliable)
		"SELECT tablename AS table_name FROM pg_catalog.pg_tables WHERE schemaname = 'public'",
		// Fallback 1: Using information_schema
		"SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'",
		// Fallback 2: Using pg_class for relations
		"SELECT relname AS table_name FROM pg_catalog.pg_class WHERE relkind = 'r' AND relnamespace = (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = 'public')",
	}
}

// MySQLQueryFactory creates queries for MySQL
type MySQLQueryFactory struct{}

// GetTablesQueries returns table queries for MySQL
func (f *MySQLQueryFactory) GetTablesQueries() []string {
	return []string{
		// Primary MySQL query
		"SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()",
		// Fallback MySQL query
		"SHOW TABLES",
	}
}

// OracleQueryFactory creates queries for Oracle
type OracleQueryFactory struct{}

// GetTablesQueries returns table queries for Oracle
func (f *OracleQueryFactory) GetTablesQueries() []string {
	return []string{
		// User's own tables (most common)
		"SELECT table_name FROM user_tables ORDER BY table_name",
		// All tables accessible to user
		"SELECT table_name FROM all_tables WHERE owner NOT IN ('SYS', 'SYSTEM', 'OUTLN', 'XDB', 'CTXSYS', 'MDSYS', 'WMSYS', 'ORDSYS', 'ORDDATA', 'APEX_030200', 'APEX_040000', 'APEX_040100', 'APEX_040200') ORDER BY table_name",
		// All tables with owner prefix
		"SELECT owner || '.' || table_name AS table_name FROM all_tables WHERE owner NOT IN ('SYS', 'SYSTEM') ORDER BY owner, table_name",
	}
}

// SQLiteQueryFactory creates queries for SQLite (including CozoDB with SQLite storage)
type SQLiteQueryFactory struct{}

// GetTablesQueries returns table queries for SQLite
func (f *SQLiteQueryFactory) GetTablesQueries() []string {
	return []string{
		// Primary: sqlite_master approach for user tables
		"SELECT name AS table_name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'",
		// Fallback: pragma_table_list approach
		"SELECT name AS table_name FROM pragma_table_list() WHERE type='table' AND schema='main' AND name NOT LIKE 'sqlite_%'",
	}
}

// GenericQueryFactory creates generic queries for unknown database types
type GenericQueryFactory struct{}

// GetTablesQueries returns generic table queries for unknown database types
func (f *GenericQueryFactory) GetTablesQueries() []string {
	return []string{
		"SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'",
		"SELECT table_name FROM information_schema.tables",
	}
}

// NewQueryFactory creates the appropriate query factory for the database type
func NewQueryFactory(dbType string) QueryFactory {
	switch dbType {
	case "postgres":
		return &PostgresQueryFactory{}
	case "mysql":
		return &MySQLQueryFactory{}
	case "oracle":
		return &OracleQueryFactory{}
	case "sqlite", "sqlite3":
		return &SQLiteQueryFactory{}
	default:
		logger.Warn("Unknown database type: %s, will use generic query factory", dbType)
		return &GenericQueryFactory{}
	}
}

// executeQueriesWithFallback tries multiple queries until one succeeds
func executeQueriesWithFallback(ctx context.Context, db domain.Database, queries []string) (domain.Rows, error) {
	var lastErr error
	var rows domain.Rows

	for i, query := range queries {
		var err error
		rows, err = db.Query(ctx, query)
		if err == nil {
			return rows, nil // Query succeeded
		}
		lastErr = err
		logger.Warn("Query %d failed: %s - Error: %v", i+1, query, err)
	}

	// All queries failed
	return nil, fmt.Errorf("all queries failed: %w", lastErr)
}

const (
	defaultTransactionTTL = 5 * time.Minute
	maxActiveTransactions = 128
)

type transactionRecord struct {
	tx         domain.Tx
	dbID       string
	lastUsed   time.Time
	timer      *time.Timer
	generation uint64
}

// DatabaseUseCase defines operations for managing database functionality
type DatabaseUseCase struct {
	repo domain.DatabaseRepository

	// transactions holds live transactions keyed by their generated IDs.
	// Each record is bound to its database and expires when idle so an
	// abandoned MCP session cannot hold a pooled connection indefinitely.
	txMu           sync.Mutex
	transactions   map[string]*transactionRecord
	transactionTTL time.Duration

	// riskWarnMu guards riskWarnAt, the minimum level for a post-execution
	// advisory (default high).
	riskWarnMu sync.Mutex
	riskWarnAt string

	// snapshots holds pre-mutation row captures for agent-driven undo.
	snapshots *snapshotStore
}

// NewDatabaseUseCase creates a new database use case
func NewDatabaseUseCase(repo domain.DatabaseRepository) *DatabaseUseCase {
	return &DatabaseUseCase{
		repo:           repo,
		transactions:   make(map[string]*transactionRecord),
		transactionTTL: defaultTransactionTTL,
		riskWarnAt:     "high",
		snapshots:      newSnapshotStore(),
	}
}

func (uc *DatabaseUseCase) storeTx(id, dbID string, tx domain.Tx) error {
	uc.txMu.Lock()
	defer uc.txMu.Unlock()
	if len(uc.transactions) >= maxActiveTransactions {
		return fmt.Errorf("maximum active transactions (%d) reached", maxActiveTransactions)
	}
	record := &transactionRecord{tx: tx, dbID: dbID, lastUsed: time.Now()}
	uc.transactions[id] = record
	uc.scheduleExpiryLocked(id, record)
	return nil
}

func (uc *DatabaseUseCase) scheduleExpiryLocked(id string, record *transactionRecord) {
	record.generation++
	generation := record.generation
	ttl := uc.transactionTTL
	if ttl <= 0 {
		ttl = defaultTransactionTTL
	}
	record.timer = time.AfterFunc(ttl, func() {
		uc.expireTx(id, generation)
	})
}

func (uc *DatabaseUseCase) touchTxLocked(id string, record *transactionRecord) {
	record.lastUsed = time.Now()
	if record.timer != nil {
		record.timer.Stop()
	}
	uc.scheduleExpiryLocked(id, record)
}

func (uc *DatabaseUseCase) expireTx(id string, generation uint64) {
	uc.txMu.Lock()
	record, ok := uc.transactions[id]
	if !ok || record.generation != generation {
		uc.txMu.Unlock()
		return
	}
	delete(uc.transactions, id)
	uc.txMu.Unlock()

	if err := record.tx.Rollback(); err != nil {
		logger.Warn("expired transaction %s rollback failed: %v", id, err)
	}
}

func (uc *DatabaseUseCase) getTx(id, dbID string) (domain.Tx, error) {
	uc.txMu.Lock()
	defer uc.txMu.Unlock()
	record, ok := uc.transactions[id]
	if !ok {
		return nil, fmt.Errorf("unknown transaction ID %q; use the transactionId returned by a previous begin action", id)
	}
	if record.dbID != dbID {
		return nil, fmt.Errorf("transaction %q belongs to database %q, not %q", id, record.dbID, dbID)
	}
	uc.touchTxLocked(id, record)
	return record.tx, nil
}

// takeTx removes and returns the transaction registered under id.
func (uc *DatabaseUseCase) takeTx(id, dbID string) (domain.Tx, error) {
	uc.txMu.Lock()
	record, ok := uc.transactions[id]
	if !ok {
		uc.txMu.Unlock()
		return nil, fmt.Errorf("unknown transaction ID %q; use the transactionId returned by a previous begin action", id)
	}
	if record.dbID != dbID {
		uc.txMu.Unlock()
		return nil, fmt.Errorf("transaction %q belongs to database %q, not %q", id, record.dbID, dbID)
	}
	delete(uc.transactions, id)
	if record.timer != nil {
		record.timer.Stop()
	}
	record.generation++
	uc.txMu.Unlock()
	return record.tx, nil
}

// CloseTransactions rolls back every live transaction. It is safe to call
// during shutdown and prevents pooled connections from being held by an
// in-flight agent session.
func (uc *DatabaseUseCase) CloseTransactions() {
	uc.txMu.Lock()
	records := uc.transactions
	uc.transactions = make(map[string]*transactionRecord)
	for _, record := range records {
		if record.timer != nil {
			record.timer.Stop()
		}
		record.generation++
	}
	uc.txMu.Unlock()

	for id, record := range records {
		if err := record.tx.Rollback(); err != nil {
			logger.Warn("shutdown rollback for transaction %s failed: %v", id, err)
		}
	}
}

func newTransactionID(dbID string) (string, error) {
	var randomBytes [16]byte
	if _, err := rand.Read(randomBytes[:]); err != nil {
		return "", fmt.Errorf("failed to generate transaction ID: %w", err)
	}
	return fmt.Sprintf("tx_%s_%s", dbID, hex.EncodeToString(randomBytes[:])), nil
}

// ListDatabases returns a list of available databases
func (uc *DatabaseUseCase) ListDatabases() []string {
	return uc.repo.ListDatabases()
}

// GetDatabaseInfo returns information about a database
func (uc *DatabaseUseCase) GetDatabaseInfo(dbID string) (map[string]interface{}, error) {
	// Get database connection
	db, err := uc.repo.GetDatabase(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database: %w", err)
	}

	// Get the database type
	dbType, err := uc.repo.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	// Create appropriate query factory based on database type
	factory := NewQueryFactory(dbType)

	// Get queries for tables
	tableQueries := factory.GetTablesQueries()

	// Execute queries with fallback
	ctx := context.Background()
	rows, err := executeQueriesWithFallback(ctx, db, tableQueries)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema information: %w", err)
	}

	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			logger.Error("error closing rows: %v", closeErr)
		}
	}()

	// Process results
	tables := []map[string]interface{}{}
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get column names: %w", err)
	}

	// Prepare for scanning
	values := make([]interface{}, len(columns))
	valuePtrs := make([]interface{}, len(columns))
	for i := range columns {
		valuePtrs[i] = &values[i]
	}

	// Process each row
	for rows.Next() {
		if err := rows.Scan(valuePtrs...); err != nil {
			continue
		}

		// Convert to map
		tableInfo := make(map[string]interface{})
		for i, colName := range columns {
			val := values[i]
			if val == nil {
				tableInfo[colName] = nil
			} else {
				switch v := val.(type) {
				case []byte:
					tableInfo[colName] = string(v)
				default:
					tableInfo[colName] = v
				}
			}
		}
		tables = append(tables, tableInfo)
	}

	// Create result
	result := map[string]interface{}{
		"database": dbID,
		"dbType":   dbType,
		"tables":   tables,
	}

	return result, nil
}

// ExecuteQuery executes a SQL query and returns the formatted results. It is
// used by internal tools and never rewrites the SQL.
func (uc *DatabaseUseCase) ExecuteQuery(ctx context.Context, dbID, query string, params []interface{}) (string, error) {
	return uc.runQuery(ctx, dbID, query, params, false, false)
}

// ExecuteQueryMasked is the agent-facing query entry: it applies the
// server-side row cap and optional content-based PII masking.
func (uc *DatabaseUseCase) ExecuteQueryMasked(ctx context.Context, dbID, query string, params []interface{}, mask bool) (string, error) {
	return uc.runQuery(ctx, dbID, query, params, mask, true)
}

// readOnlyCall reports whether writes must be refused for this call: the
// database is configured read-only, or the caller's grant holds no db:write
// or db:admin.
func readOnlyCall(ctx context.Context, db domain.Database) bool {
	return db.IsReadOnly() || CallerFromContext(ctx).ReadOnly
}

// errReadOnlyCall is the single refusal for a write reached in a read-only
// call, so every entry point reports it the same way.
func errReadOnlyCall(dbID string) error {
	return fmt.Errorf("database %q is read-only for this call; writes are not allowed", dbID)
}

// supportsReadOnlyTx reports whether the engine can open a READ ONLY
// transaction. Other engines keep the plain path (go-ora rejects read-only
// transactions), so a read-only call cannot be served there.
func supportsReadOnlyTx(dbType string) bool {
	switch dbType {
	case "postgres", "timescale", "timescaledb", "sqlite", "sqlite3":
		return true
	}
	return false
}

// errStackedReadOnly refuses a read-only SQLite call whose text holds more
// than one statement. The driver runs a whole multi-statement string, so this
// check on the raw text, not on a lexed view, is what keeps a stacked write or
// PRAGMA out of the session.
func errStackedReadOnly(dbID string) error {
	return fmt.Errorf("%w; SQLite accepts one statement per read-only call, so remove the extra statements and bind values as parameters instead of embedding ';' in the text", errReadOnlyCall(dbID))
}

// checkSingleStatement refuses a read-only call whose raw text stacks
// statements on SQLite. Other engines enforce one statement themselves.
func (uc *DatabaseUseCase) checkSingleStatement(ctx context.Context, dbID string, db domain.Database, query string) error {
	if !readOnlyCall(ctx, db) || !hasStatementSeparator(query) {
		return nil
	}
	dbType, err := uc.GetDatabaseType(dbID)
	if err != nil {
		return fmt.Errorf("failed to get database type: %w", err)
	}
	if dbType == "sqlite" || dbType == "sqlite3" {
		return errStackedReadOnly(dbID)
	}
	return nil
}

// readOnlyTx reports whether a query on dbID runs inside a READ ONLY
// transaction that is always rolled back: the call is read-only and the engine
// can open such a transaction.
func (uc *DatabaseUseCase) readOnlyTx(ctx context.Context, dbID string, db domain.Database) (bool, error) {
	if !readOnlyCall(ctx, db) {
		return false, nil
	}
	dbType, err := uc.GetDatabaseType(dbID)
	if err != nil {
		return false, fmt.Errorf("failed to get database type: %w", err)
	}
	return supportsReadOnlyTx(dbType), nil
}

// runQuery is the single scan/format path behind both query entries. capRows
// applies the database's max_rows cap to the SQL sent to the engine; audit and
// performance tracking always record the original query text.
func (uc *DatabaseUseCase) runQuery(ctx context.Context, dbID, query string, params []interface{}, mask, capRows bool) (res string, resErr error) {
	start := time.Now()
	var auditRows *int
	defer func() { audit.record(ctx, "query", dbID, query, time.Since(start), auditRows, resErr) }()

	db, err := uc.repo.GetDatabase(dbID)
	if err != nil {
		return "", fmt.Errorf("failed to get database: %w", err)
	}

	// Read-only enforcement: the query tool previously accepted any
	// statement, so an agent could mutate a read_only database through it
	// even though the execute tool refused writes. Classify the statement
	// first and fail closed before touching the database.
	if readOnlyCall(ctx, db) && IsWriteStatement(query) {
		return "", errReadOnlyCall(dbID)
	}
	if err := uc.checkSingleStatement(ctx, dbID, db, query); err != nil {
		return "", err
	}

	// Server-side row cap: ask the engine for one row past max_rows so
	// formatQueryResults still detects truncation and prints its notice.
	execQuery := query
	cappedNote := ""
	if capRows && db.MaxRows() > 0 {
		if dbType, typeErr := uc.GetDatabaseType(dbID); typeErr == nil {
			execQuery = rowCappedQuery(dbType, query, db.MaxRows()+1)
			if execQuery != query {
				cappedNote = fmt.Sprintf(" (max_rows appended LIMIT %d; add an explicit LIMIT to send the query unchanged)", db.MaxRows()+1)
			}
		}
	}

	// PostgreSQL read-only queries run inside a READ ONLY transaction that
	// is always rolled back. A SELECT can flip a session setting such as
	// set_config('default_transaction_read_only','off',false); the rollback
	// undoes that change before the pooled connection is reused. Other
	// engines keep the plain query path (go-ora rejects read-only
	// transactions). A caller whose grant holds no db:write or db:admin gets
	// the same transaction on writable connections, so a read-scoped call
	// cannot write through a function such as setval. Decided before the
	// cost gate so the estimate runs under the same boundary.
	readOnlyTx, err := uc.readOnlyTx(ctx, dbID, db)
	if err != nil {
		return "", err
	}

	// Cost gate (agent path only): estimate the statement that will actually
	// run, including any injected LIMIT, before the engine executes it.
	if capRows {
		if err := uc.enforceQueryCost(ctx, dbID, db, execQuery, params, readOnlyTx); err != nil {
			return "", err
		}
	}

	// Execute query with performance tracking so the in-process tracker
	// (slow_queries, stats, workload_suggestions fallback) reflects real
	// traffic instead of staying empty on the primary execution path.
	var out string
	var rowCount int
	_, trackErr := dbtools.GetPerformanceAnalyzer().TrackQuery(ctx, query, params, func() (_ interface{}, err error) {
		rows, release, qerr := openRows(ctx, db, readOnlyTx, execQuery, params)
		if qerr != nil {
			return nil, fmt.Errorf("query execution failed%s: %w", cappedNote, qerr)
		}
		// Deferred so the read-only transaction is rolled back even when
		// formatting panics. A release failure is returned only when no
		// earlier error is set, so the format error keeps precedence.
		defer func() {
			if relErr := release(); relErr != nil && err == nil {
				err = relErr
			}
		}()
		s, n, ferr := formatQueryResults(rows, db.MaxRows(), databaseMaskingRules(db), mask || databaseMaskPII(db))
		if ferr != nil {
			return nil, ferr
		}
		out = s
		rowCount = n
		return nil, nil
	})
	if trackErr != nil {
		return "", trackErr
	}

	// Recorded only once the call has succeeded, so an error raised after the
	// rows were formatted does not leave a row count on a failed call.
	auditRows = &rowCount
	return out, nil
}

// openRows runs query and returns its rows with a release func the caller must
// call once the rows are consumed. With readOnlyTx the statement runs in a READ
// ONLY transaction and release rolls it back, so a session setting changed by
// the statement does not outlive the call. release returns the rollback error,
// if any, so a failed rollback is not reported as success.
func openRows(ctx context.Context, conn domain.Database, readOnlyTx bool, query string, params []interface{}) (domain.Rows, func() error, error) {
	if !readOnlyTx {
		rows, err := conn.Query(ctx, query, params...)
		if err != nil {
			return nil, nil, err
		}
		return rows, func() error { closeRows(rows); return nil }, nil
	}

	tx, err := conn.Begin(ctx, &domain.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	rollback := func() error {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("rolling back read-only transaction: %w", rbErr)
		}
		return nil
	}
	rows, err := tx.Query(ctx, query, params...)
	if err != nil {
		if rbErr := rollback(); rbErr != nil {
			logger.Error("%v", rbErr)
		}
		return nil, nil, err
	}
	return rows, func() error {
		closeRows(rows)
		return rollback()
	}, nil
}

func closeRows(rows domain.Rows) {
	if err := rows.Close(); err != nil {
		logger.Error("error closing rows: %v", err)
	}
}

// databaseMaskPII reports whether the operator configured content-based PII
// masking for this database. Server config is additive-only: it forces
// masking on, and no per-request parameter can turn it off.
func databaseMaskPII(d domain.Database) bool {
	if m, ok := d.(interface{ MaskPII() bool }); ok {
		return m.MaskPII()
	}
	return false
}

// databaseMaskingRules fetches a database's configured masking rules when
// its adapter exposes them; engines or fakes without rules mask nothing.
func databaseMaskingRules(d domain.Database) []db.MaskingRule {
	if m, ok := d.(interface{ MaskingRules() []db.MaskingRule }); ok {
		return m.MaskingRules()
	}
	return nil
}

// matchMaskingRules resolves each output column to the first rule whose
// pattern matches its name. Returns nil when there is nothing to apply.
// Invalid patterns never match — config validation reports them, this
// hot path just skips.
func matchMaskingRules(columns []string, rules []db.MaskingRule) []*db.MaskingRule {
	if len(rules) == 0 || len(columns) == 0 {
		return nil
	}
	type compiledRule struct {
		re   *regexp.Regexp
		rule *db.MaskingRule
	}
	compiled := make([]compiledRule, 0, len(rules))
	for i := range rules {
		re, err := regexp.Compile(rules[i].Pattern)
		if err != nil {
			continue
		}
		compiled = append(compiled, compiledRule{re: re, rule: &rules[i]})
	}
	out := make([]*db.MaskingRule, len(columns))
	matched := false
	for ci, col := range columns {
		for _, cr := range compiled {
			if cr.re.MatchString(col) {
				out[ci] = cr.rule
				matched = true
				break
			}
		}
	}
	if !matched {
		return nil
	}
	return out
}

// applyMaskStrategy replaces one cell's value per the rule's strategy and
// reports whether a mask was applied: fixed_string swaps in the configured
// replacement, null blanks the cell (rendered as NULL), partial keeps the
// trailing keep_last characters and stars the rest. Unknown strategies pass
// through untouched so a typo degrades to visible data rather than silent
// corruption.
func applyMaskStrategy(rule *db.MaskingRule, val interface{}) (interface{}, bool) {
	switch rule.Strategy {
	case "fixed_string":
		return rule.Value, true
	case "null":
		return nil, true
	case "partial":
		return maskPartial(rule, val), true
	default:
		return val, false
	}
}

// maskPartial keeps the last keep_last characters of the value's string
// form and replaces everything before them with '*'. Values no longer than
// keep_last are fully masked so short cells cannot dodge the rule; runes
// are counted, not bytes, so multibyte text is never split. Drivers hand
// back engine-specific types — notably []byte for MySQL VARCHAR — which
// must be decoded as text before any rune arithmetic.
func maskPartial(rule *db.MaskingRule, val interface{}) string {
	var s string
	switch v := val.(type) {
	case nil:
	case []byte:
		s = string(v)
	default:
		s = fmt.Sprintf("%v", v)
	}
	runes := []rune(s)
	keep := rule.KeepLast
	if keep <= 0 || len(runes) <= keep {
		return strings.Repeat("*", len(runes))
	}
	return strings.Repeat("*", len(runes)-keep) + string(runes[len(runes)-keep:])
}

// formatQueryResults renders query results as text, stopping after maxRows
// rows when maxRows > 0 so large result sets cannot flood the client's
// context window. Values in columns matched by masks are replaced before
// rendering so sensitive data never leaves this process. The caller owns
// closing rows.
func formatQueryResults(rows domain.Rows, maxRows int, masks []db.MaskingRule, maskPII bool) (string, int, error) {
	columns, err := rows.Columns()
	if err != nil {
		return "", 0, fmt.Errorf("failed to get column names: %w", err)
	}
	colMasks := matchMaskingRules(columns, masks)

	var resultText strings.Builder
	resultText.WriteString("Results:\n\n")
	resultText.WriteString(strings.Join(columns, "\t") + "\n")
	resultText.WriteString(strings.Repeat("-", 80) + "\n")

	// Prepare for scanning
	values := make([]interface{}, len(columns))
	valuePtrs := make([]interface{}, len(columns))
	for i := range columns {
		valuePtrs[i] = &values[i]
	}

	rowCount := 0
	truncated := false
	maskedCells := 0
	for rows.Next() {
		if maxRows > 0 && rowCount >= maxRows {
			truncated = true
			break
		}
		rowCount++
		if scanErr := rows.Scan(valuePtrs...); scanErr != nil {
			return "", 0, fmt.Errorf("failed to scan row: %w", scanErr)
		}

		// Convert to strings and print
		var rowText []string
		for i := range columns {
			val := values[i]
			if colMasks != nil && colMasks[i] != nil {
				if masked, applied := applyMaskStrategy(colMasks[i], val); applied {
					val = masked
					maskedCells++
				}
			}
			if val == nil {
				rowText = append(rowText, "NULL")
				continue
			}
			var cell string
			switch v := val.(type) {
			case []byte:
				cell = string(v)
			default:
				cell = fmt.Sprintf("%v", v)
			}
			if maskPII {
				if masked := maskPIIInText(cell, columns[i]); masked != cell {
					cell = masked
					maskedCells++
				}
			}
			rowText = append(rowText, cell)
		}
		resultText.WriteString(strings.Join(rowText, "\t") + "\n")
	}
	if err = rows.Err(); err != nil {
		return "", 0, fmt.Errorf("error reading rows: %w", err)
	}

	if truncated {
		resultText.WriteString(fmt.Sprintf("\nTruncated: showing first %d rows (max_rows=%d). Refine the query with LIMIT or tighter filters to see more.", rowCount, maxRows))
		resultText.WriteString(fmt.Sprintf("\nTotal rows shown: %d", rowCount))
	} else {
		resultText.WriteString(fmt.Sprintf("\nTotal rows: %d", rowCount))
	}
	if maskedCells > 0 {
		resultText.WriteString(fmt.Sprintf("\nMasked cells: %d (masking_rules active)", maskedCells))
	}
	return resultText.String(), rowCount, nil
}

// ExecuteStatement executes a SQL statement (INSERT, UPDATE, DELETE)
func (uc *DatabaseUseCase) ExecuteStatement(ctx context.Context, dbID, statement string, params []interface{}) (res string, resErr error) {
	start := time.Now()
	var auditRows *int
	defer func() { audit.record(ctx, "execute", dbID, statement, time.Since(start), auditRows, resErr) }()

	db, err := uc.repo.GetDatabase(dbID)
	if err != nil {
		return "", fmt.Errorf("failed to get database: %w", err)
	}

	// Read-only enforcement: refuse any data-modifying statement when the
	// connection was opened with read_only: true (issue #41) or the caller
	// holds no write scope.
	if readOnlyCall(ctx, db) {
		return "", errReadOnlyCall(dbID)
	}

	// Pre-mutation safety net: capture the rows a DELETE/UPDATE is about to
	// affect so the mutation can be reversed. Best-effort — an introspection
	// failure must never block the mutation the operator asked for.
	snapshotID := ""
	if mutKindRe.MatchString(strings.TrimSpace(stripSQLLiterals(statement))) {
		if sid, snapErr := uc.captureMutationSnapshot(ctx, db, dbID, statement); snapErr == nil {
			snapshotID = sid
		} else {
			logger.Warn("pre-mutation snapshot for %s failed (execution continues): %v", dbID, snapErr)
		}
	}

	var out string
	_, trackErr := dbtools.GetPerformanceAnalyzer().TrackQuery(ctx, statement, params, func() (interface{}, error) {
		result, xerr := db.Exec(ctx, statement, params...)
		if xerr != nil {
			return nil, fmt.Errorf("statement execution failed: %w", xerr)
		}

		// Get rows affected
		rowsAffected, aerr := result.RowsAffected()
		auditRows = knownRows(rowsAffected, aerr)
		if aerr != nil {
			rowsAffected = 0
		}

		// Get last insert ID (if applicable)
		lastInsertID, ierr := result.LastInsertId()
		if ierr != nil {
			lastInsertID = 0
		}

		out = fmt.Sprintf("Statement executed successfully.\nRows affected: %d\nLast insert ID: %d", rowsAffected, lastInsertID)
		if snapshotID != "" {
			out += fmt.Sprintf("\nSnapshot: %s (undo with the transaction tool's rollback_snapshot action)", snapshotID)
		}
		return nil, nil
	})
	if trackErr != nil {
		return "", trackErr
	}

	// Post-execution advisory: a destructive statement that DID run must be
	// visible in the result, not only in the audit log. Never blocks and
	// never changes the outcome.
	if notice := uc.postExecutionRiskNotice(ctx, dbID, statement); notice != "" {
		out += notice
	}

	return out, nil
}

// SetRiskWarnAt configures the minimum post-execution advisory level
// (low|medium|high|critical). An invalid value falls back to the default
// (high) rather than silently disabling advisories.
func (uc *DatabaseUseCase) SetRiskWarnAt(level string) {
	valid := map[string]bool{"low": true, "medium": true, "high": true, "critical": true}
	uc.riskWarnMu.Lock()
	defer uc.riskWarnMu.Unlock()
	if !valid[level] {
		level = "high"
	}
	uc.riskWarnAt = level
}

func (uc *DatabaseUseCase) currentRiskWarnAt() string {
	uc.riskWarnMu.Lock()
	defer uc.riskWarnMu.Unlock()
	return uc.riskWarnAt
}

// postExecutionRiskNotice renders the advisory appended after a successful
// execution: the static classification upgraded with live rewrite-size
// estimates. Empty when the statement's risk is below the configured level.
func (uc *DatabaseUseCase) postExecutionRiskNotice(ctx context.Context, dbID, statement string) string {
	risk := AnalyzeStatementRisk(statement)
	if riskOrder[strings.ToLower(risk.Risk)] < riskOrder[uc.currentRiskWarnAt()] {
		return ""
	}
	uc.enrichWithRewriteSizes(ctx, dbID, stripSQLLiterals(statement), &risk)
	out := "\n\n\u26a0 Risk notice: this statement was " + strings.ToUpper(risk.Risk[:1]) + risk.Risk[1:] + " risk"
	for _, n := range risk.Notes {
		out += "\n- " + n
	}
	return out
}

// ExecuteTransaction executes operations in a transaction. Actions:
//   - "begin": opens a real transaction and returns its ID in metadata
//   - "execute": runs a statement inside the transaction identified by txID
//   - "commit": commits and retires the transaction ID
//   - "rollback": rolls back and retires the transaction ID
func (uc *DatabaseUseCase) ExecuteTransaction(ctx context.Context, dbID, action string, txID string,
	statement string, params []interface{}, readOnly bool) (res string, meta map[string]interface{}, resErr error) {

	start := time.Now()
	var auditRows *int
	defer func() { audit.record(ctx, "tx_"+action, dbID, statement, time.Since(start), auditRows, resErr) }()

	switch action {
	case "begin":
		db, err := uc.repo.GetDatabase(dbID)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get database: %w", err)
		}

		// Read-only enforcement: refuse write transactions when the
		// connection was opened with read_only: true (issue #41).
		if !readOnly && db.IsReadOnly() {
			return "", nil, errReadOnlyCall(dbID)
		}
		// A read-only caller always gets a READ ONLY transaction, which the
		// engine must be able to provide.
		if CallerFromContext(ctx).ReadOnly {
			dbType, typeErr := uc.GetDatabaseType(dbID)
			if typeErr != nil {
				return "", nil, fmt.Errorf("failed to get database type: %w", typeErr)
			}
			if !supportsReadOnlyTx(dbType) {
				return "", nil, fmt.Errorf("database %q (%s) cannot start a read-only transaction, which this call requires", dbID, dbType)
			}
			readOnly = true
		}

		tx, err := db.Begin(ctx, &domain.TxOptions{ReadOnly: readOnly})
		if err != nil {
			return "", nil, fmt.Errorf("failed to start transaction: %w", err)
		}

		newTxID, err := newTransactionID(dbID)
		if err != nil {
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				return "", nil, fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
			}
			return "", nil, err
		}
		if err := uc.storeTx(newTxID, dbID, tx); err != nil {
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				return "", nil, fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
			}
			return "", nil, err
		}

		return "Transaction started", map[string]interface{}{"transactionId": newTxID}, nil

	case "commit":
		tx, err := uc.takeTx(txID, dbID)
		if err != nil {
			return "", nil, err
		}
		if err := tx.Commit(); err != nil {
			return "", nil, fmt.Errorf("failed to commit transaction %q: %w", txID, err)
		}
		return "Transaction committed", map[string]interface{}{"transactionId": txID}, nil

	case "rollback":
		tx, err := uc.takeTx(txID, dbID)
		if err != nil {
			return "", nil, err
		}
		if err := tx.Rollback(); err != nil {
			return "", nil, fmt.Errorf("failed to roll back transaction %q: %w", txID, err)
		}
		return "Transaction rolled back", map[string]interface{}{"transactionId": txID}, nil

	case "execute":
		db, err := uc.repo.GetDatabase(dbID)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get database: %w", err)
		}
		tx, err := uc.getTx(txID, dbID)
		if err != nil {
			return "", nil, err
		}

		// Defense-in-depth read-only guard for engines that do not enforce
		// read-only transactions themselves.
		if readOnlyCall(ctx, db) && IsWriteStatement(statement) {
			return "", nil, errReadOnlyCall(dbID)
		}
		if err := uc.checkSingleStatement(ctx, dbID, db, statement); err != nil {
			return "", nil, err
		}

		result, err := tx.Exec(ctx, statement, params...)
		if err != nil {
			return "", nil, fmt.Errorf("statement execution failed in transaction: %w", err)
		}

		rowsAffected, err := result.RowsAffected()
		auditRows = knownRows(rowsAffected, err)
		if err != nil {
			rowsAffected = 0
		}
		lastInsertID, err := result.LastInsertId()
		if err != nil {
			lastInsertID = 0
		}

		return fmt.Sprintf("Statement executed in transaction.\nRows affected: %d\nLast insert ID: %d", rowsAffected, lastInsertID),
			map[string]interface{}{"transactionId": txID}, nil

	default:
		return "", nil, fmt.Errorf("invalid transaction action: %s", action)
	}
}

// GetDatabaseType returns the type of a database by ID
func (uc *DatabaseUseCase) GetDatabaseType(dbID string) (string, error) {
	return uc.repo.GetDatabaseType(dbID)
}

// IsLazyLoading returns whether lazy loading mode is enabled
func (uc *DatabaseUseCase) IsLazyLoading() bool {
	return uc.repo.IsLazyLoading()
}
