package usecase

import (
	"context"
	"fmt"
	"strings"

	"github.com/FreePeak/db-mcp-server/internal/logger"
)

// BuildExplainSQL renders the engine-appropriate EXPLAIN statement.
// analyze requests actual execution with plan statistics where supported
// (PostgreSQL, MySQL); SQLite only supports static plans and Oracle uses
// a two-step EXPLAIN PLAN FOR flow handled by ExecuteExplain.
func BuildExplainSQL(dbType, statement string, analyze bool) string {
	switch dbType {
	case "postgres", "timescale", "timescaledb":
		if analyze {
			return fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS) %s", statement)
		}
		return fmt.Sprintf("EXPLAIN %s", statement)
	case "mysql":
		if analyze {
			return fmt.Sprintf("EXPLAIN ANALYZE %s", statement)
		}
		return fmt.Sprintf("EXPLAIN %s", statement)
	case "sqlite", "sqlite3":
		// SQLite has no executing variant; QUERY PLAN gives the tree.
		return fmt.Sprintf("EXPLAIN QUERY PLAN %s", statement)
	default:
		if analyze {
			return fmt.Sprintf("EXPLAIN ANALYZE %s", statement)
		}
		return fmt.Sprintf("EXPLAIN %s", statement)
	}
}

// ExecuteExplain returns the execution plan for a statement without
// (normally) executing it. With analyze=true on engines that support it,
// the statement runs and timing/buffer statistics are included — writes
// remain blocked on read_only databases by the shared SQL classifier,
// which scans through the EXPLAIN prefix.
func (uc *DatabaseUseCase) ExecuteExplain(ctx context.Context, dbID, statement string, analyze bool) (string, error) {
	statement = strings.TrimSpace(statement)
	if statement == "" {
		return "", fmt.Errorf("statement parameter must not be empty")
	}

	db, err := uc.repo.GetDatabase(dbID)
	if err != nil {
		return "", fmt.Errorf("failed to get database: %w", err)
	}

	// The classifier sees through the EXPLAIN prefix, so data-modifying
	// statements are refused here exactly as in ExecuteQuery.
	if readOnlyCall(ctx, db) && IsWriteStatement(statement) {
		return "", errReadOnlyCall(dbID)
	}

	dbType, err := uc.repo.GetDatabaseType(dbID)
	if err != nil {
		return "", fmt.Errorf("failed to get database type: %w", err)
	}

	// analyze executes the statement, so its estimate is checked first when
	// the database has a cost limit.
	if analyze {
		if limit := queryCostLimit(ctx, db); limit > 0 {
			readOnlyTx, err := uc.readOnlyTx(ctx, dbID, db)
			if err != nil {
				return "", err
			}
			if err := uc.checkQueryCost(ctx, dbID, db, dbType, statement, nil, readOnlyTx, limit); err != nil {
				return "", err
			}
		}
	}

	// Oracle requires two steps: populate PLAN_TABLE, then display it.
	// Note EXPLAIN PLAN FOR writes to PLAN_TABLE, so it fails on
	// engine-level read-only sessions — an intentional safety property.
	if dbType == "oracle" {
		if _, err := uc.ExecuteStatement(ctx, dbID, fmt.Sprintf("EXPLAIN PLAN FOR %s", statement), nil); err != nil {
			return "", fmt.Errorf("explain plan failed: %w", err)
		}
		return uc.ExecuteQuery(ctx, dbID, "SELECT * FROM TABLE(DBMS_XPLAN.DISPLAY)", nil)
	}

	explainSQL := BuildExplainSQL(strings.ToLower(dbType), statement, analyze)
	result, err := uc.ExecuteQuery(ctx, dbID, explainSQL, nil)
	if err != nil {
		return "", fmt.Errorf("explain failed: %w", err)
	}
	// Close the loop from plan to fix (backlog #9): when the advisor finds
	// uncovered columns for this statement's predicates, point at concrete
	// DDL right under the plan. Advisory only; failures never mask the plan.
	if advice, aerr := uc.SuggestIndexes(ctx, dbID, statement); aerr == nil && strings.Contains(advice, "CREATE INDEX") {
		result += "\n\n--- Index suggestions (heuristic) ---\n" + advice
	}
	logger.Info("EXPLAIN executed on %s (%s): analyzed=%v", dbID, dbType, analyze)
	return result, nil
}
