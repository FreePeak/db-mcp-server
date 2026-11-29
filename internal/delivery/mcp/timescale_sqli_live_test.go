package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/FreePeak/cortex/pkg/server"
)

// TestTimescaleSQLInjection_Live sends injected parameter values through the
// TimescaleDB handlers against a real engine. Each payload tries to create a
// marker table, which must never appear; the drop payload must leave its
// victim view in place. Skips when the TimescaleDB container is unreachable.
func TestTimescaleSQLInjection_Live(t *testing.T) {
	raw, uc := openTimescaleLive(t)

	const (
		marker = "dbmcp_sqli_marker"
		target = "dbmcp_sqli_target"
		victim = "dbmcp_sqli_victim"
	)
	// reset returns the database to the fixtures each case expects.
	reset := func(t *testing.T) {
		t.Helper()
		for _, stmt := range []string{
			`DROP MATERIALIZED VIEW IF EXISTS dbmcp_sqli_victim, dbmcp_sqli_view, dbmcp_sqli_v2`,
			`DROP TABLE IF EXISTS dbmcp_sqli_target, dbmcp_sqli_marker`,
			`CREATE TABLE dbmcp_sqli_target (time TIMESTAMPTZ NOT NULL, v DOUBLE PRECISION)`,
			`SELECT create_hypertable('dbmcp_sqli_target', 'time')`,
			`CREATE MATERIALIZED VIEW dbmcp_sqli_victim AS SELECT 1 AS x`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("fixture %q failed: %v", stmt, err)
			}
		}
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DROP MATERIALIZED VIEW IF EXISTS dbmcp_sqli_victim, dbmcp_sqli_view, dbmcp_sqli_v2`,
			`DROP TABLE IF EXISTS dbmcp_sqli_target, dbmcp_sqli_marker`,
		} {
			_, _ = raw.Exec(stmt)
		}
	})

	cases := []struct {
		name   string
		params map[string]interface{}
	}{
		// Identifier position: the first statement is valid, the second is the payload.
		{"enable_compression target_table as identifier", map[string]interface{}{
			"operation":    "enable_compression",
			"target_table": target + " SET (timescaledb.compress = true); CREATE TABLE " + marker + " (id int) --",
		}},
		// Literal position: the payload closes the quoted value and ends the statement.
		{"disable_compression target_table as literal", map[string]interface{}{
			"operation":    "disable_compression",
			"target_table": "x'; CREATE TABLE " + marker + " (id int); --",
		}},
		{"drop_continuous_aggregate view_name as identifier", map[string]interface{}{
			"operation": "drop_continuous_aggregate",
			"view_name": victim + "; CREATE TABLE " + marker + " (id int) --",
		}},
		// Fragment position: raw SQL by contract, so the payload must keep the
		// rest of the generated CREATE MATERIALIZED VIEW valid to reach the marker.
		{"create_continuous_aggregate where_condition as fragment", map[string]interface{}{
			"operation":       "create_continuous_aggregate",
			"view_name":       "dbmcp_sqli_view",
			"source_table":    "test_data.sensor_readings",
			"time_column":     "time",
			"bucket_interval": "1 hour",
			"where_condition": "1=1 GROUP BY time_bucket WITH NO DATA; CREATE TABLE " + marker + " (id int); CREATE MATERIALIZED VIEW dbmcp_sqli_v2 AS SELECT 1 AS time_bucket WHERE true",
		}},
		{"time_series_query where_condition as fragment", map[string]interface{}{
			"operation":       "time_series_query",
			"target_table":    "test_data.sensor_readings",
			"time_column":     "time",
			"bucket_interval": "1 hour",
			"where_condition": "1=1 GROUP BY time_bucket; CREATE TABLE " + marker + " (id int); SELECT 1 AS time_bucket WHERE true",
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reset(t)
			err := runTimescaleOp(uc, tc.params)
			t.Logf("handler returned: %v", err)

			var markerExists bool
			if err := raw.QueryRow(`SELECT to_regclass('public.` + marker + `') IS NOT NULL`).Scan(&markerExists); err != nil {
				t.Fatalf("marker check failed: %v", err)
			}
			if markerExists {
				t.Errorf("injected statement executed: table %s was created", marker)
			}

			var victimExists bool
			if err := raw.QueryRow(`SELECT to_regclass('public.` + victim + `') IS NOT NULL`).Scan(&victimExists); err != nil {
				t.Fatalf("victim check failed: %v", err)
			}
			if !victimExists {
				t.Errorf("injected statement dropped %s", victim)
			}
		})
	}
}

// runTimescaleOp dispatches one TimescaleDB operation through the tool handler
// and returns the handler error, if any.
func runTimescaleOp(uc UseCaseProvider, params map[string]interface{}) error {
	_, err := NewTimescaleDBTool().HandleRequest(context.Background(), server.ToolCallRequest{Parameters: params}, "tsdb", uc)
	return err
}

// TestTimescaleLegitParams_Live keeps ordinary, non-hostile parameters working
// after quoting: schema-qualified names, literal time ranges and expression
// fragments containing quoted strings. Skips when TimescaleDB is unreachable.
func TestTimescaleLegitParams_Live(t *testing.T) {
	_, uc := openTimescaleLive(t)

	out := callReadOnly(t, uc, map[string]interface{}{
		"operation":       "time_series_query",
		"target_table":    "test_data.sensor_readings",
		"time_column":     "time",
		"bucket_interval": "1 hour",
		"start_time":      "2000-01-01",
		"end_time":        "2100-01-01",
		"aggregations":    "AVG(temperature) AS avg_temp",
		"where_condition": "sensor_id >= 0 AND location <> 'lab'",
	})
	if !strings.Contains(out, "avg_temp") {
		t.Errorf("expected aggregated time-series output, got:\n%s", out)
	}
}
