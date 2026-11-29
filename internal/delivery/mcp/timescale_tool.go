package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/FreePeak/cortex/pkg/server"
	cortextools "github.com/FreePeak/cortex/pkg/tools"
	"github.com/lib/pq"
)

// validIdentifier matches valid SQL identifiers
var validIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// sanitizeIdentifier validates and escapes a SQL identifier
func sanitizeIdentifier(identifier string) string {
	if identifier == "" {
		return ""
	}
	if strings.Contains(identifier, "\x00") {
		return ""
	}
	if validIdentifier.MatchString(identifier) {
		return identifier
	}
	return "\"" + strings.ReplaceAll(identifier, "\"", "\"\"") + "\""
}

// quoteRelation quotes a table or view name, which may be schema-qualified,
// one part at a time so that user input cannot end the identifier.
func quoteRelation(name string) string {
	parts := strings.Split(name, ".")
	for i, part := range parts {
		parts[i] = sanitizeIdentifier(part)
	}
	return strings.Join(parts, ".")
}

// checkSQLFragment rejects an expression parameter that could end the statement
// or comment out the rest of it. Expression parameters are raw SQL by contract,
// so only statement and comment boundaries are fenced here.
func checkSQLFragment(name, value string) error {
	if strings.ContainsAny(value, ";") || strings.Contains(value, "--") || strings.Contains(value, "/*") {
		return fmt.Errorf("%s must be a SQL expression without ';', '--' or '/*'", name)
	}
	return nil
}

// TimescaleDBTool implements a tool for TimescaleDB operations
type TimescaleDBTool struct {
	name        string
	description string
}

// NewTimescaleDBTool creates a new TimescaleDB tool
func NewTimescaleDBTool() *TimescaleDBTool {
	return &TimescaleDBTool{
		name:        "timescaledb",
		description: "Perform TimescaleDB operations",
	}
}

// GetName returns the name of the tool
func (t *TimescaleDBTool) GetName() string {
	return t.name
}

// GetDescription returns the description of the tool
func (t *TimescaleDBTool) GetDescription(dbID string) string {
	if dbID == "" {
		return t.description
	}
	return fmt.Sprintf("%s on %s", t.description, dbID)
}

// CreateTool creates the TimescaleDB tool
func (t *TimescaleDBTool) CreateTool(name string, dbID string) interface{} {
	// Create main tool that describes the available operations
	mainTool := cortextools.NewTool(
		name,
		cortextools.WithDescription(t.GetDescription(dbID)),
		cortextools.WithString("operation",
			cortextools.Description("TimescaleDB operation to perform"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to perform the operation on"),
		),
	)

	return mainTool
}

// CreateHypertableTool creates a specific tool for hypertable creation
func (t *TimescaleDBTool) CreateHypertableTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Create TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'create_hypertable'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to convert to a hypertable"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("The timestamp column for the hypertable"),
			cortextools.Required(),
		),
		cortextools.WithString("chunk_time_interval",
			cortextools.Description("Time interval for chunks (e.g., '1 day')"),
		),
		cortextools.WithString("partitioning_column",
			cortextools.Description("Optional column for space partitioning"),
		),
		cortextools.WithBoolean("if_not_exists",
			cortextools.Description("Skip if hypertable already exists"),
		),
	)
}

// CreateListHypertablesTool creates a specific tool for listing hypertables
func (t *TimescaleDBTool) CreateListHypertablesTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("List TimescaleDB hypertables on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'list_hypertables'"),
			cortextools.Required(),
		),
	)
}

// CreateCompressionEnableTool creates a tool for enabling compression on a hypertable
func (t *TimescaleDBTool) CreateCompressionEnableTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Enable compression on TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'enable_compression'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to enable compression on"),
			cortextools.Required(),
		),
		cortextools.WithString("after",
			cortextools.Description("Time interval after which to compress chunks (e.g., '7 days')"),
		),
	)
}

// CreateCompressionDisableTool creates a tool for disabling compression on a hypertable
func (t *TimescaleDBTool) CreateCompressionDisableTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Disable compression on TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'disable_compression'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to disable compression on"),
			cortextools.Required(),
		),
	)
}

// CreateCompressionPolicyAddTool creates a tool for adding a compression policy
func (t *TimescaleDBTool) CreateCompressionPolicyAddTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Add compression policy to TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'add_compression_policy'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to add compression policy to"),
			cortextools.Required(),
		),
		cortextools.WithString("interval",
			cortextools.Description("Time interval after which to compress chunks (e.g., '30 days')"),
			cortextools.Required(),
		),
		cortextools.WithString("segment_by",
			cortextools.Description("Column to use for segmenting data during compression"),
		),
		cortextools.WithString("order_by",
			cortextools.Description("Column(s) to use for ordering data during compression"),
		),
	)
}

// CreateCompressionPolicyRemoveTool creates a tool for removing a compression policy
func (t *TimescaleDBTool) CreateCompressionPolicyRemoveTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Remove compression policy from TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'remove_compression_policy'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to remove compression policy from"),
			cortextools.Required(),
		),
	)
}

// CreateCompressionSettingsTool creates a tool for retrieving compression settings
func (t *TimescaleDBTool) CreateCompressionSettingsTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Get compression settings for TimescaleDB hypertable on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'get_compression_settings'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to get compression settings for"),
			cortextools.Required(),
		),
	)
}

// CreateRetentionPolicyTool creates a specific tool for managing retention policies
func (t *TimescaleDBTool) CreateRetentionPolicyTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Manage TimescaleDB retention policies on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be one of: add_retention_policy, remove_retention_policy, get_retention_policy"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to manage retention policy for"),
			cortextools.Required(),
		),
		cortextools.WithString("retention_interval",
			cortextools.Description("Time interval for data retention (e.g., '30 days', '6 months')"),
		),
	)
}

// CreateTimeSeriesQueryTool creates a specific tool for time-series queries
func (t *TimescaleDBTool) CreateTimeSeriesQueryTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Execute time-series queries on TimescaleDB %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'time_series_query'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to query"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("The timestamp column for time bucketing"),
			cortextools.Required(),
		),
		cortextools.WithString("bucket_interval",
			cortextools.Description("Time bucket interval (e.g., '1 hour', '1 day')"),
			cortextools.Required(),
		),
		cortextools.WithString("start_time",
			cortextools.Description("Start of time range (e.g., '2023-01-01')"),
		),
		cortextools.WithString("end_time",
			cortextools.Description("End of time range (e.g., '2023-01-31')"),
		),
		cortextools.WithString("aggregations",
			cortextools.Description("Comma-separated list of aggregations (e.g., 'AVG(temp),MAX(temp),COUNT(*)')"),
		),
		cortextools.WithString("where_condition",
			cortextools.Description("Additional WHERE conditions"),
		),
		cortextools.WithString("group_by",
			cortextools.Description("Additional GROUP BY columns (comma-separated)"),
		),
		cortextools.WithString("order_by",
			cortextools.Description("Order by clause (default: time_bucket)"),
		),
		cortextools.WithString("window_functions",
			cortextools.Description("Window functions to include (e.g. 'LAG(value) OVER (ORDER BY time_bucket) AS prev_value')"),
		),
		cortextools.WithString("limit",
			cortextools.Description("Maximum number of rows to return"),
		),
		cortextools.WithBoolean("format_pretty",
			cortextools.Description("Whether to format the response in a more readable way"),
		),
	)
}

// CreateTimeSeriesAnalyzeTool creates a specific tool for analyzing time-series data
func (t *TimescaleDBTool) CreateTimeSeriesAnalyzeTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Analyze time-series data patterns on TimescaleDB %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'analyze_time_series'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to analyze"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("The timestamp column"),
			cortextools.Required(),
		),
		cortextools.WithString("start_time",
			cortextools.Description("Start of time range (e.g., '2023-01-01')"),
		),
		cortextools.WithString("end_time",
			cortextools.Description("End of time range (e.g., '2023-01-31')"),
		),
	)
}

// CreateContinuousAggregateTool creates a specific tool for creating continuous aggregates
func (t *TimescaleDBTool) CreateContinuousAggregateTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Create TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'create_continuous_aggregate'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name for the continuous aggregate view"),
			cortextools.Required(),
		),
		cortextools.WithString("source_table",
			cortextools.Description("Source table with raw data"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("Time column to bucket"),
			cortextools.Required(),
		),
		cortextools.WithString("bucket_interval",
			cortextools.Description("Time bucket interval (e.g., '1 hour', '1 day')"),
			cortextools.Required(),
		),
		cortextools.WithString("aggregations",
			cortextools.Description("Comma-separated list of aggregations (e.g., 'AVG(temp),MAX(temp),COUNT(*)')"),
		),
		cortextools.WithString("where_condition",
			cortextools.Description("WHERE condition to filter source data"),
		),
		cortextools.WithBoolean("with_data",
			cortextools.Description("Whether to materialize data immediately"),
		),
		cortextools.WithBoolean("refresh_policy",
			cortextools.Description("Whether to add a refresh policy"),
		),
		cortextools.WithString("refresh_interval",
			cortextools.Description("Refresh interval (e.g., '1 day')"),
		),
	)
}

// CreateContinuousAggregateRefreshTool creates a specific tool for refreshing continuous aggregates
func (t *TimescaleDBTool) CreateContinuousAggregateRefreshTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Refresh TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'refresh_continuous_aggregate'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view"),
			cortextools.Required(),
		),
		cortextools.WithString("start_time",
			cortextools.Description("Start of time range to refresh (e.g., '2023-01-01')"),
		),
		cortextools.WithString("end_time",
			cortextools.Description("End of time range to refresh (e.g., '2023-01-31')"),
		),
	)
}

// CreateContinuousAggregateDropTool creates a specific tool for dropping continuous aggregates
func (t *TimescaleDBTool) CreateContinuousAggregateDropTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Drop TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'drop_continuous_aggregate'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view to drop"),
			cortextools.Required(),
		),
		cortextools.WithBoolean("cascade",
			cortextools.Description("Whether to drop dependent objects as well"),
		),
	)
}

// CreateContinuousAggregateListTool creates a specific tool for listing continuous aggregates
func (t *TimescaleDBTool) CreateContinuousAggregateListTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("List TimescaleDB continuous aggregates on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'list_continuous_aggregates'"),
			cortextools.Required(),
		),
	)
}

// CreateContinuousAggregateInfoTool creates a specific tool for getting continuous aggregate information
func (t *TimescaleDBTool) CreateContinuousAggregateInfoTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Get information about a TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'get_continuous_aggregate_info'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view"),
			cortextools.Required(),
		),
	)
}

// CreateContinuousAggregatePolicyAddTool creates a specific tool for adding a refresh policy
func (t *TimescaleDBTool) CreateContinuousAggregatePolicyAddTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Add refresh policy to TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'add_continuous_aggregate_policy'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view"),
			cortextools.Required(),
		),
		cortextools.WithString("start_offset",
			cortextools.Description("How far to look back for data to refresh (e.g., '1 week')"),
			cortextools.Required(),
		),
		cortextools.WithString("end_offset",
			cortextools.Description("How recent of data to refresh (e.g., '1 hour')"),
			cortextools.Required(),
		),
		cortextools.WithString("schedule_interval",
			cortextools.Description("How often to refresh data (e.g., '1 day')"),
			cortextools.Required(),
		),
	)
}

// CreateContinuousAggregatePolicyRemoveTool creates a specific tool for removing a refresh policy
func (t *TimescaleDBTool) CreateContinuousAggregatePolicyRemoveTool(name string, dbID string) interface{} {
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(fmt.Sprintf("Remove refresh policy from TimescaleDB continuous aggregate on %s", dbID)),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'remove_continuous_aggregate_policy'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view"),
			cortextools.Required(),
		),
	)
}

// CreateUnifiedTool creates a unified TimescaleDB tool (delegates to CreateTool with empty dbID)
func (t *TimescaleDBTool) CreateUnifiedTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("%s. Available databases: %s", t.description, strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("TimescaleDB operation to perform"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to perform the operation on"),
		),
	)
}

// CreateUnifiedTimeSeriesQueryTool creates a unified time-series query tool with database parameter
func (t *TimescaleDBTool) CreateUnifiedTimeSeriesQueryTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("Execute time-series queries on TimescaleDB. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'time_series_query'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to query"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("The timestamp column for time bucketing"),
			cortextools.Required(),
		),
		cortextools.WithString("bucket_interval",
			cortextools.Description("Time bucket interval (e.g., '1 hour', '1 day')"),
			cortextools.Required(),
		),
		cortextools.WithString("start_time",
			cortextools.Description("Start of time range (e.g., '2023-01-01')"),
		),
		cortextools.WithString("end_time",
			cortextools.Description("End of time range (e.g., '2023-01-31')"),
		),
		cortextools.WithString("aggregations",
			cortextools.Description("Comma-separated list of aggregations (e.g., 'AVG(temp),MAX(temp),COUNT(*)')"),
		),
		cortextools.WithString("where_condition",
			cortextools.Description("Additional WHERE conditions"),
		),
		cortextools.WithString("group_by",
			cortextools.Description("Additional GROUP BY columns (comma-separated)"),
		),
		cortextools.WithString("order_by",
			cortextools.Description("Order by clause (default: time_bucket)"),
		),
		cortextools.WithString("window_functions",
			cortextools.Description("Window functions to include (e.g. 'LAG(value) OVER (ORDER BY time_bucket) AS prev_value')"),
		),
		cortextools.WithString("limit",
			cortextools.Description("Maximum number of rows to return"),
		),
		cortextools.WithBoolean("format_pretty",
			cortextools.Description("Whether to format the response in a more readable way"),
		),
	)
}

// CreateUnifiedTimeSeriesAnalyzeTool creates a unified time-series analyze tool with database parameter
func (t *TimescaleDBTool) CreateUnifiedTimeSeriesAnalyzeTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("Analyze time-series data patterns on TimescaleDB. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'analyze_time_series'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The table to analyze"),
			cortextools.Required(),
		),
		cortextools.WithString("time_column",
			cortextools.Description("The timestamp column"),
			cortextools.Required(),
		),
		cortextools.WithString("start_time",
			cortextools.Description("Start of time range (e.g., '2023-01-01')"),
		),
		cortextools.WithString("end_time",
			cortextools.Description("End of time range (e.g., '2023-01-31')"),
		),
	)
}

// CreateUnifiedListHypertablesTool creates a unified read-only tool for
// listing hypertables across databases
func (t *TimescaleDBTool) CreateUnifiedListHypertablesTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("List TimescaleDB hypertables. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'list_hypertables'"),
			cortextools.Required(),
		),
	)
}

// CreateUnifiedCompressionSettingsTool creates a unified read-only tool for
// inspecting hypertable compression settings across databases
func (t *TimescaleDBTool) CreateUnifiedCompressionSettingsTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("Get compression settings for a TimescaleDB hypertable. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'get_compression_settings'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to get compression settings for"),
			cortextools.Required(),
		),
	)
}

// CreateUnifiedRetentionPolicyTool creates a unified read-only tool for
// inspecting retention policies across databases
func (t *TimescaleDBTool) CreateUnifiedRetentionPolicyTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("Get the retention policy configured on a TimescaleDB hypertable. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'get_retention_policy'"),
			cortextools.Required(),
		),
		cortextools.WithString("target_table",
			cortextools.Description("The hypertable to get the retention policy for"),
			cortextools.Required(),
		),
	)
}

// CreateUnifiedContinuousAggregateListTool creates a unified read-only tool
// for listing continuous aggregates across databases
func (t *TimescaleDBTool) CreateUnifiedContinuousAggregateListTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("List TimescaleDB continuous aggregates. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'list_continuous_aggregates'"),
			cortextools.Required(),
		),
	)
}

// CreateUnifiedContinuousAggregateInfoTool creates a unified read-only tool
// for one continuous aggregate's details across databases
func (t *TimescaleDBTool) CreateUnifiedContinuousAggregateInfoTool(name string, dbList []string) interface{} {
	desc := fmt.Sprintf("Get details of one TimescaleDB continuous aggregate view. Available databases: %s", strings.Join(dbList, ", "))
	return cortextools.NewTool(
		name,
		cortextools.WithDescription(desc),
		cortextools.WithString("database",
			cortextools.Description(fmt.Sprintf("Database ID to use. Available: %s", strings.Join(dbList, ", "))),
			cortextools.Required(),
		),
		cortextools.WithString("operation",
			cortextools.Description("The operation must be 'get_continuous_aggregate_info'"),
			cortextools.Required(),
		),
		cortextools.WithString("view_name",
			cortextools.Description("Name of the continuous aggregate view"),
			cortextools.Required(),
		),
	)
}

// HandleRequest handles a tool request
func (t *TimescaleDBTool) HandleRequest(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract parameters from the request
	if request.Parameters == nil {
		return nil, fmt.Errorf("missing parameters")
	}

	operation, ok := request.Parameters["operation"].(string)
	if !ok || operation == "" {
		return nil, fmt.Errorf("operation parameter is required")
	}

	// Route to the appropriate handler based on the operation
	switch strings.ToLower(operation) {
	case "create_hypertable":
		return t.handleCreateHypertable(ctx, request, dbID, useCase)
	case "list_hypertables":
		return t.handleListHypertables(ctx, request, dbID, useCase)
	case "enable_compression":
		return t.handleEnableCompression(ctx, request, dbID, useCase)
	case "disable_compression":
		return t.handleDisableCompression(ctx, request, dbID, useCase)
	case "add_compression_policy":
		return t.handleAddCompressionPolicy(ctx, request, dbID, useCase)
	case "remove_compression_policy":
		return t.handleRemoveCompressionPolicy(ctx, request, dbID, useCase)
	case "get_compression_settings":
		return t.handleGetCompressionSettings(ctx, request, dbID, useCase)
	case "add_retention_policy":
		return t.handleAddRetentionPolicy(ctx, request, dbID, useCase)
	case "remove_retention_policy":
		return t.handleRemoveRetentionPolicy(ctx, request, dbID, useCase)
	case "get_retention_policy":
		return t.handleGetRetentionPolicy(ctx, request, dbID, useCase)
	case "time_series_query":
		return t.handleTimeSeriesQuery(ctx, request, dbID, useCase)
	case "analyze_time_series":
		return t.handleTimeSeriesAnalyze(ctx, request, dbID, useCase)
	case "create_continuous_aggregate":
		return t.handleCreateContinuousAggregate(ctx, request, dbID, useCase)
	case "refresh_continuous_aggregate":
		return t.handleRefreshContinuousAggregate(ctx, request, dbID, useCase)
	case "drop_continuous_aggregate":
		return t.handleDropContinuousAggregate(ctx, request, dbID, useCase)
	case "list_continuous_aggregates":
		return t.handleListContinuousAggregates(ctx, request, dbID, useCase)
	case "get_continuous_aggregate_info":
		return t.handleGetContinuousAggregateInfo(ctx, request, dbID, useCase)
	case "add_continuous_aggregate_policy":
		return t.handleAddContinuousAggregatePolicy(ctx, request, dbID, useCase)
	case "remove_continuous_aggregate_policy":
		return t.handleRemoveContinuousAggregatePolicy(ctx, request, dbID, useCase)
	default:
		return map[string]interface{}{"message": fmt.Sprintf("Operation '%s' not implemented yet", operation)}, nil
	}
}

// handleCreateHypertable handles the create_hypertable operation
func (t *TimescaleDBTool) handleCreateHypertable(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	timeColumn, ok := request.Parameters["time_column"].(string)
	if !ok || timeColumn == "" {
		return nil, fmt.Errorf("time_column parameter is required")
	}

	// Extract optional parameters
	chunkTimeInterval := getStringParam(request.Parameters, "chunk_time_interval")
	partitioningColumn := getStringParam(request.Parameters, "partitioning_column")
	ifNotExists := getBoolParam(request.Parameters, "if_not_exists")

	// Build the SQL statement to create a hypertable
	sql := buildCreateHypertableSQL(targetTable, timeColumn, chunkTimeInterval, partitioningColumn, ifNotExists)

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Execute the statement
	result, err := useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create hypertable: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully created hypertable '%s' with time column '%s'", targetTable, timeColumn),
		"details": result,
	}, nil
}

// ensureTimescaleExtension verifies the timescaledb extension is present
// before an operation runs. Lazy-loading mode registers these tools on
// PostgreSQL config type alone — probing pg_extension at startup would
// force a connection, defeating lazy loading — so a plain-PostgreSQL
// database surfaces here at call time; degrade with actionable guidance
// rather than a raw catalog error.
func ensureTimescaleExtension(ctx context.Context, dbID string, useCase UseCaseProvider) error {
	res, err := useCase.ExecuteQuery(ctx, dbID, "SELECT count(*) AS n FROM pg_extension WHERE extname = 'timescaledb'", nil)
	if err != nil {
		return fmt.Errorf("cannot verify timescaledb extension on %q: %w", dbID, err)
	}
	if !strings.Contains(res, " 1") {
		return fmt.Errorf("the timescaledb extension is not installed on %q; enable it with CREATE EXTENSION timescaledb before using TimescaleDB tools", dbID)
	}
	return nil
}

// handleListHypertables handles the list_hypertables operation.
func (t *TimescaleDBTool) handleListHypertables(ctx context.Context, _ server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}
	if !strings.EqualFold(dbType, "postgres") && !strings.EqualFold(dbType, "timescale") && !strings.EqualFold(dbType, "timescaledb") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}
	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}

	// Build the SQL query to list hypertables. The public information view
	// (not _timescaledb_catalog) is stable across TimescaleDB releases — the
	// old catalog query broke when dimension.column_type changed from text
	// to an OID.
	sql := `
		SELECT hypertable_name, hypertable_schema, primary_dimension AS time_column,
			num_dimensions, num_chunks, compression_enabled, owner
		FROM timescaledb_information.hypertables
		ORDER BY hypertable_schema, hypertable_name
	`

	// Execute the query (ExecuteQuery, not ExecuteStatement: listing is a
	// pure SELECT and must stay available on read_only databases)
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list hypertables: %w", err)
	}

	return map[string]interface{}{
		"message": "Successfully retrieved hypertables list",
		"details": result,
	}, nil
}

// handleEnableCompression handles the enable_compression operation
func (t *TimescaleDBTool) handleEnableCompression(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Extract optional interval parameter
	afterInterval := getStringParam(request.Parameters, "after")

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Build the SQL statement to enable compression
	sql := fmt.Sprintf("ALTER TABLE %s SET (timescaledb.compress = true)", quoteRelation(targetTable))

	// Execute the statement
	_, err = useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to enable compression: %w", err)
	}

	var message string
	// If interval is specified, add compression policy
	if afterInterval != "" {
		// Build the SQL statement for compression policy
		policySQL := fmt.Sprintf("SELECT add_compression_policy(%s, INTERVAL %s)", pq.QuoteLiteral(targetTable), pq.QuoteLiteral(afterInterval))

		// Execute the statement
		_, err = useCase.ExecuteStatement(ctx, dbID, policySQL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to add compression policy: %w", err)
		}

		message = fmt.Sprintf("Successfully enabled compression on hypertable '%s' with automatic compression after '%s'", targetTable, afterInterval)
	} else {
		message = fmt.Sprintf("Successfully enabled compression on hypertable '%s'", targetTable)
	}

	return map[string]interface{}{
		"message": message,
	}, nil
}

// handleDisableCompression handles the disable_compression operation
func (t *TimescaleDBTool) handleDisableCompression(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// First, find and remove any existing compression policy
	policyQuery := fmt.Sprintf(
		"SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_name = %s AND proc_name = 'policy_compression'",
		pq.QuoteLiteral(targetTable),
	)

	policyResult, err := useCase.ExecuteStatement(ctx, dbID, policyQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to check for existing compression policy: %w", err)
	}

	// Check if a policy exists and remove it
	if policyResult != "" && policyResult != "[]" {
		// Parse the JSON result
		var policies []map[string]interface{}
		if err := json.Unmarshal([]byte(policyResult), &policies); err != nil {
			return nil, fmt.Errorf("failed to parse policy result: %w", err)
		}

		if len(policies) > 0 && policies[0]["job_id"] != nil {
			// Remove the policy
			jobID := policies[0]["job_id"]
			removePolicyQuery := fmt.Sprintf("SELECT remove_compression_policy(%v)", jobID)
			_, err = useCase.ExecuteStatement(ctx, dbID, removePolicyQuery, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to remove compression policy: %w", err)
			}
		}
	}

	// Build the SQL statement to disable compression
	sql := fmt.Sprintf("ALTER TABLE %s SET (timescaledb.compress = false)", quoteRelation(targetTable))

	// Execute the statement
	_, err = useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to disable compression: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully disabled compression on hypertable '%s'", targetTable),
	}, nil
}

// handleAddCompressionPolicy handles the add_compression_policy operation
func (t *TimescaleDBTool) handleAddCompressionPolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	interval, ok := request.Parameters["interval"].(string)
	if !ok || interval == "" {
		return nil, fmt.Errorf("interval parameter is required")
	}

	// Extract optional parameters
	segmentBy := getStringParam(request.Parameters, "segment_by")
	orderBy := getStringParam(request.Parameters, "order_by")

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// First, check if compression is enabled
	compressionQuery := fmt.Sprintf(
		"SELECT compress FROM timescaledb_information.hypertables WHERE hypertable_name = %s",
		pq.QuoteLiteral(targetTable),
	)

	compressionResult, err := useCase.ExecuteStatement(ctx, dbID, compressionQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to check compression status: %w", err)
	}

	// Parse the result to check if compression is enabled
	var hypertables []map[string]interface{}
	if err := json.Unmarshal([]byte(compressionResult), &hypertables); err != nil {
		return nil, fmt.Errorf("failed to parse hypertable info: %w", err)
	}

	if len(hypertables) == 0 {
		return nil, fmt.Errorf("table '%s' is not a hypertable", targetTable)
	}

	isCompressed := false
	if compress, ok := hypertables[0]["compress"]; ok && compress != nil {
		isCompressed = fmt.Sprintf("%v", compress) == "true"
	}

	// If compression isn't enabled, enable it first
	if !isCompressed {
		enableSQL := fmt.Sprintf("ALTER TABLE %s SET (timescaledb.compress = true)", quoteRelation(targetTable))
		_, err = useCase.ExecuteStatement(ctx, dbID, enableSQL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to enable compression: %w", err)
		}
	}

	// Build the compression policy SQL
	var policyQueryBuilder strings.Builder
	policyQueryBuilder.WriteString(fmt.Sprintf("SELECT add_compression_policy(%s, INTERVAL %s", pq.QuoteLiteral(targetTable), pq.QuoteLiteral(interval)))

	if segmentBy != "" {
		policyQueryBuilder.WriteString(fmt.Sprintf(", segmentby => %s", pq.QuoteLiteral(segmentBy)))
	}

	if orderBy != "" {
		policyQueryBuilder.WriteString(fmt.Sprintf(", orderby => %s", pq.QuoteLiteral(orderBy)))
	}

	policyQueryBuilder.WriteString(")")

	// Execute the statement to add the compression policy
	_, err = useCase.ExecuteStatement(ctx, dbID, policyQueryBuilder.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to add compression policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully added compression policy to hypertable '%s'", targetTable),
	}, nil
}

// handleRemoveCompressionPolicy handles the remove_compression_policy operation
func (t *TimescaleDBTool) handleRemoveCompressionPolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Find the policy ID
	policyQuery := fmt.Sprintf(
		"SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_name = %s AND proc_name = 'policy_compression'",
		pq.QuoteLiteral(targetTable),
	)

	policyResult, err := useCase.ExecuteStatement(ctx, dbID, policyQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to find compression policy: %w", err)
	}

	// Parse the result to get the job ID
	var policies []map[string]interface{}
	if err := json.Unmarshal([]byte(policyResult), &policies); err != nil {
		return nil, fmt.Errorf("failed to parse policy info: %w", err)
	}

	if len(policies) == 0 {
		return map[string]interface{}{
			"message": fmt.Sprintf("No compression policy found for hypertable '%s'", targetTable),
		}, nil
	}

	jobID := policies[0]["job_id"]
	if jobID == nil {
		return nil, fmt.Errorf("invalid job ID for compression policy")
	}

	// Remove the policy
	removeSQL := fmt.Sprintf("SELECT remove_compression_policy(%v)", jobID)
	_, err = useCase.ExecuteStatement(ctx, dbID, removeSQL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to remove compression policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully removed compression policy from hypertable '%s'", targetTable),
	}, nil
}

// handleGetCompressionSettings handles the get_compression_settings operation
func (t *TimescaleDBTool) handleGetCompressionSettings(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}

	// One catalog read covers the column settings and the compression policy
	// schedule; an empty result means compression is not enabled on this
	// table (or it is not a hypertable at all). ExecuteQuery rather than
	// ExecuteStatement: this is a pure SELECT and must stay available on
	// read_only databases. Results pass through as rendered text — the
	// previous json.Unmarshal never worked because query results are not
	// JSON.
	sql := fmt.Sprintf(`
		SELECT cs.attname AS column_name,
			cs.segmentby_column_index, cs.orderby_column_index,
			j.schedule_interval AS compression_interval
		FROM timescaledb_information.compression_settings cs
		LEFT JOIN timescaledb_information.jobs j
			ON j.hypertable_name = cs.hypertable_name AND j.proc_name = 'policy_compression'
		WHERE cs.hypertable_name = %s
		ORDER BY cs.segmentby_column_index NULLS LAST, cs.orderby_column_index NULLS LAST
	`, pq.QuoteLiteral(targetTable))

	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get compression settings: %w", err)
	}
	return map[string]interface{}{
		"message": fmt.Sprintf("Compression settings for hypertable '%s' (empty result means compression is not enabled)", targetTable),
		"details": result,
	}, nil
}

// handleAddRetentionPolicy handles the add_retention_policy operation
func (t *TimescaleDBTool) handleAddRetentionPolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	retentionInterval, ok := request.Parameters["retention_interval"].(string)
	if !ok || retentionInterval == "" {
		return nil, fmt.Errorf("retention_interval parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Build the SQL statement to add a retention policy
	sql := fmt.Sprintf("SELECT add_retention_policy(%s, INTERVAL %s)", pq.QuoteLiteral(targetTable), pq.QuoteLiteral(retentionInterval))

	// Execute the statement
	result, err := useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to add retention policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully added retention policy to '%s' with interval '%s'", targetTable, retentionInterval),
		"details": result,
	}, nil
}

// handleRemoveRetentionPolicy handles the remove_retention_policy operation
func (t *TimescaleDBTool) handleRemoveRetentionPolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// First, find the policy job ID
	findPolicySQL := fmt.Sprintf(
		"SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_name = %s AND proc_name = 'policy_retention'",
		pq.QuoteLiteral(targetTable),
	)

	// Execute the statement to find the policy
	policyResult, err := useCase.ExecuteStatement(ctx, dbID, findPolicySQL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to find retention policy: %w", err)
	}

	// Check if we found a policy
	if policyResult == "[]" || policyResult == "" {
		return map[string]interface{}{
			"message": fmt.Sprintf("No retention policy found for table '%s'", targetTable),
		}, nil
	}

	// Now remove the policy - assuming we received a JSON array with the job_id
	removeSQL := fmt.Sprintf(
		"SELECT remove_retention_policy((SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_name = %s AND proc_name = 'policy_retention' LIMIT 1))",
		pq.QuoteLiteral(targetTable),
	)

	// Execute the statement to remove the policy
	result, err := useCase.ExecuteStatement(ctx, dbID, removeSQL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to remove retention policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully removed retention policy from '%s'", targetTable),
		"details": result,
	}, nil
}

// handleGetRetentionPolicy handles the get_retention_policy operation
func (t *TimescaleDBTool) handleGetRetentionPolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	targetTable, ok := request.Parameters["target_table"].(string)
	if !ok || targetTable == "" {
		return nil, fmt.Errorf("target_table parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}
	// Build the SQL query to get retention policy details. schedule_interval
	// lives on the jobs view; job_stats no longer carries it.
	sql := fmt.Sprintf(`
		SELECT
			%s as hypertable_name,
			j.schedule_interval as retention_interval,
			CASE WHEN j.job_id IS NOT NULL THEN true ELSE false END as retention_enabled
		FROM timescaledb_information.jobs j
		WHERE j.hypertable_name = %s AND j.proc_name = 'policy_retention'
	`, pq.QuoteLiteral(targetTable), pq.QuoteLiteral(targetTable))

	// ExecuteQuery rather than ExecuteStatement: this is a pure SELECT and
	// must stay available on read_only databases.
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get retention policy: %w", err)
	}

	// Rendered output carries a header even when zero rows match, which is
	// why the old `result == "[]"` emptiness check never fired.
	return map[string]interface{}{
		"message": fmt.Sprintf("Retention policy for table '%s' (empty result means none is configured)", targetTable),
		"details": result,
	}, nil
}

// handleTimeSeriesQuery handles the time_series_query operation
func (t *TimescaleDBTool) handleTimeSeriesQuery(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}
	sql, err := buildTimeSeriesQuerySQL(request.Parameters)
	if err != nil {
		return nil, err
	}
	bucketInterval := getStringParam(request.Parameters, "bucket_interval")
	formatPretty := getBoolParam(request.Parameters, "format_pretty")

	// ExecuteQuery rather than ExecuteStatement: this is a pure SELECT and
	// must stay available on read_only databases
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to execute time-series query: %w", err)
	}

	// Generate the response
	response := map[string]interface{}{
		"message": "Successfully retrieved time-series data",
		"details": result,
	}

	// Add metadata if pretty format is requested
	if formatPretty {
		// Try to parse the result JSON for better presentation
		var resultData []map[string]interface{}
		if err := json.Unmarshal([]byte(result), &resultData); err == nil {
			// Add statistics about the data
			numRows := len(resultData)
			response = addMetadata(response, "num_rows", numRows)
			response = addMetadata(response, "time_bucket_interval", bucketInterval)

			if numRows > 0 {
				// Extract time range from the data if available
				if firstBucket, ok := resultData[0]["time_bucket"].(string); ok {
					response = addMetadata(response, "first_bucket", firstBucket)
				}
				if lastBucket, ok := resultData[numRows-1]["time_bucket"].(string); ok {
					response = addMetadata(response, "last_bucket", lastBucket)
				}
			}
		}
	}

	return response, nil
}

// buildTimeSeriesQuerySQL composes the time_series_query statement from the
// caller's parameters. The handler executes this exact text and the scope
// check classifies it, so both must share this one builder.
func buildTimeSeriesQuerySQL(params map[string]interface{}) (string, error) {
	// Extract required parameters
	targetTable, ok := params["target_table"].(string)
	if !ok || targetTable == "" {
		return "", fmt.Errorf("target_table parameter is required")
	}

	timeColumn, ok := params["time_column"].(string)
	if !ok || timeColumn == "" {
		return "", fmt.Errorf("time_column parameter is required")
	}

	bucketInterval, ok := params["bucket_interval"].(string)
	if !ok || bucketInterval == "" {
		return "", fmt.Errorf("bucket_interval parameter is required")
	}

	// Extract optional parameters
	startTimeStr := getStringParam(params, "start_time")
	endTimeStr := getStringParam(params, "end_time")
	aggregations := getStringParam(params, "aggregations")
	whereCondition := getStringParam(params, "where_condition")
	groupBy := getStringParam(params, "group_by")
	orderBy := getStringParam(params, "order_by")
	windowFunctions := getStringParam(params, "window_functions")
	limitStr := getStringParam(params, "limit")
	for _, fragment := range []struct{ name, value string }{
		{"aggregations", aggregations},
		{"where_condition", whereCondition},
		{"group_by", groupBy},
		{"order_by", orderBy},
		{"window_functions", windowFunctions},
	} {
		if err := checkSQLFragment(fragment.name, fragment.value); err != nil {
			return "", err
		}
	}

	// Set default values for optional parameters
	if aggregations == "" {
		aggregations = "count(*) as count"
	}

	// Build WHERE clause
	whereClause := ""
	if startTimeStr != "" && endTimeStr != "" {
		whereClause = fmt.Sprintf("%s BETWEEN %s AND %s", sanitizeIdentifier(timeColumn), pq.QuoteLiteral(startTimeStr), pq.QuoteLiteral(endTimeStr))
		if whereCondition != "" {
			whereClause = fmt.Sprintf("%s AND %s", whereClause, whereCondition)
		}
	} else if whereCondition != "" {
		whereClause = whereCondition
	} else {
		whereClause = "1=1" // Always true if no conditions
	}

	// Set default group by if not provided
	if groupBy == "" {
		groupBy = "time_bucket"
	} else {
		groupBy = fmt.Sprintf("time_bucket, %s", groupBy)
	}

	// Set default order by if not provided
	if orderBy == "" {
		orderBy = "time_bucket"
	}

	// Set default limit if not provided
	limit := 1000 // Default limit
	if limitStr != "" {
		if parsedLimit, err := strconv.Atoi(limitStr); err == nil && parsedLimit > 0 {
			limit = parsedLimit
		}
	}

	// Build the base SQL query
	var sql string
	if windowFunctions == "" {
		// Simple query without window functions
		sql = fmt.Sprintf(`
			SELECT 
				time_bucket(%s, %s) as time_bucket,
				%s
			FROM 
				%s
			WHERE 
				%s
			GROUP BY 
				%s
			ORDER BY 
				%s
			LIMIT %d
		`, pq.QuoteLiteral(bucketInterval), sanitizeIdentifier(timeColumn), aggregations, quoteRelation(targetTable), whereClause, groupBy, orderBy, limit)
	} else {
		// Query with window functions - need to use a subquery
		sql = fmt.Sprintf(`
			SELECT 
				time_bucket,
				%s,
				%s
			FROM (
				SELECT 
					time_bucket(%s, %s) as time_bucket,
					%s
				FROM 
					%s
				WHERE 
					%s
				GROUP BY 
					%s
				ORDER BY 
					%s
			) AS sub
			ORDER BY 
				%s
			LIMIT %d
		`, aggregations, windowFunctions, pq.QuoteLiteral(bucketInterval), sanitizeIdentifier(timeColumn), aggregations, quoteRelation(targetTable), whereClause, groupBy, orderBy, orderBy, limit)
	}

	return sql, nil
}

// buildTimeSeriesAnalyzeSQL composes the analyze_time_series statement from the
// caller's parameters. The handler executes this exact text and the scope
// check classifies it, so both must share this one builder.
func buildTimeSeriesAnalyzeSQL(params map[string]interface{}) (string, error) {
	// Extract required parameters
	targetTable, ok := params["target_table"].(string)
	if !ok || targetTable == "" {
		return "", fmt.Errorf("target_table parameter is required")
	}

	timeColumn, ok := params["time_column"].(string)
	if !ok || timeColumn == "" {
		return "", fmt.Errorf("time_column parameter is required")
	}

	// Extract optional parameters
	startTimeStr := getStringParam(params, "start_time")
	endTimeStr := getStringParam(params, "end_time")

	// Build WHERE clause
	whereClause := ""
	if startTimeStr != "" && endTimeStr != "" {
		whereClause = fmt.Sprintf("WHERE %s BETWEEN %s AND %s", sanitizeIdentifier(timeColumn), pq.QuoteLiteral(startTimeStr), pq.QuoteLiteral(endTimeStr))
	}

	col := sanitizeIdentifier(timeColumn)
	// Build the SQL query for basic time series analysis
	sql := fmt.Sprintf(`
		SELECT 
			COUNT(*) as row_count,
			MIN(%s) as min_time,
			MAX(%s) as max_time,
			(MAX(%s) - MIN(%s)) as time_span,
			COUNT(DISTINCT date_trunc('day', %s)) as unique_days
		FROM 
			%s
		%s
	`, col, col, col, col, col, quoteRelation(targetTable), whereClause)

	return sql, nil
}

// handleTimeSeriesAnalyze handles the analyze_time_series operation
func (t *TimescaleDBTool) handleTimeSeriesAnalyze(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}
	sql, err := buildTimeSeriesAnalyzeSQL(request.Parameters)
	if err != nil {
		return nil, err
	}

	// ExecuteQuery rather than ExecuteStatement: this is a pure SELECT and
	// must stay available on read_only databases
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to analyze time-series data: %w", err)
	}

	return map[string]interface{}{
		"message": "Successfully analyzed time-series data",
		"details": result,
	}, nil
}

// handleCreateContinuousAggregate handles the create_continuous_aggregate operation
func (t *TimescaleDBTool) handleCreateContinuousAggregate(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	sourceTable, ok := request.Parameters["source_table"].(string)
	if !ok || sourceTable == "" {
		return nil, fmt.Errorf("source_table parameter is required")
	}

	timeColumn, ok := request.Parameters["time_column"].(string)
	if !ok || timeColumn == "" {
		return nil, fmt.Errorf("time_column parameter is required")
	}

	bucketInterval, ok := request.Parameters["bucket_interval"].(string)
	if !ok || bucketInterval == "" {
		return nil, fmt.Errorf("bucket_interval parameter is required")
	}

	// Extract optional parameters
	aggregationsStr := getStringParam(request.Parameters, "aggregations")
	whereCondition := getStringParam(request.Parameters, "where_condition")
	withData := getBoolParam(request.Parameters, "with_data")
	refreshPolicy := getBoolParam(request.Parameters, "refresh_policy")
	refreshInterval := getStringParam(request.Parameters, "refresh_interval")

	// Parse aggregations from comma-separated string
	if err := checkSQLFragment("aggregations", aggregationsStr); err != nil {
		return nil, err
	}
	if err := checkSQLFragment("where_condition", whereCondition); err != nil {
		return nil, err
	}
	var aggregationsParts []string
	if aggregationsStr != "" {
		aggregationsParts = strings.Split(aggregationsStr, ",")
	} else {
		// Default aggregation if none specified
		aggregationsParts = []string{"COUNT(*) AS count"}
	}

	// Build the SQL statement to create a continuous aggregate
	var builder strings.Builder
	builder.WriteString("CREATE MATERIALIZED VIEW ")
	builder.WriteString(quoteRelation(viewName))
	builder.WriteString("\nAS SELECT\n    time_bucket(")
	builder.WriteString(pq.QuoteLiteral(bucketInterval))
	builder.WriteString(", ")
	builder.WriteString(sanitizeIdentifier(timeColumn))
	builder.WriteString(") AS time_bucket")

	// Add aggregations
	for _, agg := range aggregationsParts {
		builder.WriteString(",\n    ")
		builder.WriteString(strings.TrimSpace(agg))
	}

	// Add FROM clause
	builder.WriteString("\nFROM ")
	builder.WriteString(quoteRelation(sourceTable))

	// Add WHERE clause if specified
	if whereCondition != "" {
		builder.WriteString("\nWHERE ")
		builder.WriteString(whereCondition)
	}

	// Add GROUP BY clause
	builder.WriteString("\nGROUP BY time_bucket")

	// Add WITH DATA or WITH NO DATA
	if withData {
		builder.WriteString("\nWITH DATA")
	} else {
		builder.WriteString("\nWITH NO DATA")
	}

	// Execute the statement
	_, err := useCase.ExecuteStatement(ctx, dbID, builder.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create continuous aggregate: %w", err)
	}

	// Add refresh policy if requested
	if refreshPolicy && refreshInterval != "" {
		policySQL := fmt.Sprintf("SELECT add_continuous_aggregate_policy(%s, start_offset => INTERVAL '1 week', end_offset => INTERVAL '1 hour', schedule_interval => INTERVAL %s)", pq.QuoteLiteral(viewName), pq.QuoteLiteral(refreshInterval))
		_, err := useCase.ExecuteStatement(ctx, dbID, policySQL, nil)
		if err != nil {
			return map[string]interface{}{
				"message": fmt.Sprintf("Created continuous aggregate '%s' but failed to add refresh policy: %s", viewName, err.Error()),
			}, nil
		}
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully created continuous aggregate '%s'", viewName),
		"sql":     builder.String(),
	}, nil
}

// handleRefreshContinuousAggregate handles the refresh_continuous_aggregate operation
func (t *TimescaleDBTool) handleRefreshContinuousAggregate(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	// Extract optional parameters
	startTimeStr := getStringParam(request.Parameters, "start_time")
	endTimeStr := getStringParam(request.Parameters, "end_time")

	// Build the SQL statement to refresh a continuous aggregate
	var sql string
	if startTimeStr != "" && endTimeStr != "" {
		sql = fmt.Sprintf("CALL refresh_continuous_aggregate(%s, %s, %s)",
			pq.QuoteLiteral(viewName), pq.QuoteLiteral(startTimeStr), pq.QuoteLiteral(endTimeStr))
	} else {
		sql = fmt.Sprintf("CALL refresh_continuous_aggregate(%s, NULL, NULL)", pq.QuoteLiteral(viewName))
	}

	// Execute the statement
	_, err := useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to refresh continuous aggregate: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully refreshed continuous aggregate '%s'", viewName),
	}, nil
}

// handleDropContinuousAggregate handles the drop_continuous_aggregate operation
func (t *TimescaleDBTool) handleDropContinuousAggregate(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	// Extract optional parameters
	cascade := getBoolParam(request.Parameters, "cascade")

	// Build the SQL statement to drop a continuous aggregate
	sql := fmt.Sprintf("DROP MATERIALIZED VIEW %s", quoteRelation(viewName))

	if cascade {
		sql += " CASCADE"
	}

	// Execute the statement
	_, err := useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to drop continuous aggregate: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully dropped continuous aggregate '%s'", viewName),
	}, nil
}

// handleListContinuousAggregates handles the list_continuous_aggregates operation
func (t *TimescaleDBTool) handleListContinuousAggregates(ctx context.Context, _ server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}

	// Build the SQL query to list continuous aggregates. The information
	// view's columns changed across TimescaleDB releases (source_table /
	// bucket_interval are gone); these are the current stable names.
	sql := `
		SELECT hypertable_name, view_schema, view_name, view_owner,
			materialized_only, compression_enabled,
			materialization_hypertable_name AS storage_table
		FROM timescaledb_information.continuous_aggregates
		ORDER BY hypertable_name, view_name
	`

	// ExecuteQuery rather than ExecuteStatement: this is a pure SELECT and
	// must stay available on read_only databases.
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list continuous aggregates: %w", err)
	}

	return map[string]interface{}{
		"message": "Successfully retrieved continuous aggregates list",
		"details": result,
	}, nil
}

// handleGetContinuousAggregateInfo handles the get_continuous_aggregate_info operation
func (t *TimescaleDBTool) handleGetContinuousAggregateInfo(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	if err := ensureTimescaleExtension(ctx, dbID, useCase); err != nil {
		return nil, err
	}

	// Build the SQL query to get continuous aggregate information. The
	// information view's columns changed across TimescaleDB releases; these
	// are the current stable names (source_table/bucket_interval are gone).
	sql := fmt.Sprintf(`
		SELECT
			hypertable_name,
			view_schema,
			view_name,
			view_owner,
			materialized_only,
			compression_enabled,
			materialization_hypertable_name AS storage_table,
			view_definition
		FROM timescaledb_information.continuous_aggregates
		WHERE view_name = %s
	`, pq.QuoteLiteral(viewName))

	// ExecuteQuery rather than ExecuteStatement: this is a pure SELECT and
	// must stay available on read_only databases.
	result, err := useCase.ExecuteQuery(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get continuous aggregate info: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully retrieved continuous aggregate information for '%s'", viewName),
		"details": result,
	}, nil
}

// handleAddContinuousAggregatePolicy handles the add_continuous_aggregate_policy operation
func (t *TimescaleDBTool) handleAddContinuousAggregatePolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	startOffset, ok := request.Parameters["start_offset"].(string)
	if !ok || startOffset == "" {
		return nil, fmt.Errorf("start_offset parameter is required")
	}

	endOffset, ok := request.Parameters["end_offset"].(string)
	if !ok || endOffset == "" {
		return nil, fmt.Errorf("end_offset parameter is required")
	}

	scheduleInterval, ok := request.Parameters["schedule_interval"].(string)
	if !ok || scheduleInterval == "" {
		return nil, fmt.Errorf("schedule_interval parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Build the SQL statement to add a continuous aggregate policy
	sql := fmt.Sprintf("SELECT add_continuous_aggregate_policy(%s, start_offset => INTERVAL %s, end_offset => INTERVAL %s, schedule_interval => INTERVAL %s)",
		pq.QuoteLiteral(viewName), pq.QuoteLiteral(startOffset), pq.QuoteLiteral(endOffset), pq.QuoteLiteral(scheduleInterval))

	// Execute the statement
	_, err = useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to add continuous aggregate policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully added continuous aggregate policy to '%s'", viewName),
	}, nil
}

// handleRemoveContinuousAggregatePolicy handles the remove_continuous_aggregate_policy operation
func (t *TimescaleDBTool) handleRemoveContinuousAggregatePolicy(ctx context.Context, request server.ToolCallRequest, dbID string, useCase UseCaseProvider) (interface{}, error) {
	// Extract required parameters
	viewName, ok := request.Parameters["view_name"].(string)
	if !ok || viewName == "" {
		return nil, fmt.Errorf("view_name parameter is required")
	}

	// Check if the database is PostgreSQL (TimescaleDB requires PostgreSQL)
	dbType, err := useCase.GetDatabaseType(dbID)
	if err != nil {
		return nil, fmt.Errorf("failed to get database type: %w", err)
	}

	if !strings.Contains(strings.ToLower(dbType), "postgres") {
		return nil, fmt.Errorf("TimescaleDB operations are only supported on PostgreSQL databases")
	}

	// Build the SQL statement to remove a continuous aggregate policy
	sql := fmt.Sprintf("SELECT remove_continuous_aggregate_policy(%s)", pq.QuoteLiteral(viewName))

	// Execute the statement
	_, err = useCase.ExecuteStatement(ctx, dbID, sql, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to remove continuous aggregate policy: %w", err)
	}

	return map[string]interface{}{
		"message": fmt.Sprintf("Successfully removed continuous aggregate policy from '%s'", viewName),
	}, nil
}

// getStringParam safely extracts a string parameter from a parameter map
func getStringParam(params map[string]interface{}, key string) string {
	if value, ok := params[key].(string); ok {
		return value
	}
	return ""
}

// getBoolParam safely extracts a boolean parameter from a parameter map
func getBoolParam(params map[string]interface{}, key string) bool {
	if value, ok := params[key].(bool); ok {
		return value
	}
	return false
}

// buildCreateHypertableSQL constructs the SQL statement to create a hypertable
func buildCreateHypertableSQL(table, timeColumn, chunkTimeInterval, partitioningColumn string, ifNotExists bool) string {
	var args []string

	// Add required arguments: table name and time column (identifiers, not string literals)
	args = append(args, quoteRelation(table))
	args = append(args, sanitizeIdentifier(timeColumn))

	// Build optional parameters
	var options []string

	if chunkTimeInterval != "" {
		options = append(options, fmt.Sprintf("chunk_time_interval => interval %s", pq.QuoteLiteral(chunkTimeInterval)))
	}

	if partitioningColumn != "" {
		options = append(options, fmt.Sprintf("partitioning_column => %s", sanitizeIdentifier(partitioningColumn)))
	}

	options = append(options, fmt.Sprintf("if_not_exists => %t", ifNotExists))

	// Construct the full SQL statement
	sql := fmt.Sprintf("SELECT create_hypertable(%s", strings.Join(args, ", "))

	if len(options) > 0 {
		sql += ", " + strings.Join(options, ", ")
	}

	sql += ")"

	return sql
}

// RegisterTimescaleDBTools registers TimescaleDB tools
func RegisterTimescaleDBTools(registry interface{}) error {
	// Cast the registry to the expected type
	toolRegistry, ok := registry.(*ToolTypeFactory)
	if !ok {
		return fmt.Errorf("invalid registry type")
	}

	// Create the TimescaleDB tool
	tool := NewTimescaleDBTool()

	// Register it with the factory
	toolRegistry.Register(tool)

	return nil
}
