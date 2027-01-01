package writer

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/SteelMorgan/1c-log-checker/internal/domain"
)

// techLogConn remembers the INSERT into logs.tech_log and the values of its rows.
type techLogConn struct {
	driver.Conn
	query string
	rows  [][]any
}

type techLogBatch struct {
	driver.Batch
	conn *techLogConn
}

func (c *techLogConn) PrepareBatch(_ context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	if strings.Contains(query, "logs.tech_log") {
		c.query = query
		return &techLogBatch{conn: c}, nil
	}
	return &techLogBatch{conn: &techLogConn{}}, nil
}

func (b *techLogBatch) Append(v ...any) error {
	b.conn.rows = append(b.conn.rows, v)
	return nil
}

func (b *techLogBatch) Send() error { return nil }

// schemaColumns returns the columns of logs.tech_log as a clean installation creates them.
func schemaColumns(t *testing.T) []string {
	t.Helper()
	sql, err := os.ReadFile("../../deploy/clickhouse/init/20_full_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	table := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS logs\.tech_log \((.*?)\n\)`).FindSubmatch(sql)
	if table == nil {
		t.Fatal("logs.tech_log is not found in the schema")
	}
	var columns []string
	for _, m := range regexp.MustCompile(`(?m)^\s+(\w+) `).FindAllSubmatch(table[1], -1) {
		columns = append(columns, string(m[1]))
	}
	return columns
}

// The place of a column differs between a clean installation and an upgraded one, so every value has to go to its column by name.
func TestTechLogInsertNamesColumns(t *testing.T) {
	c := &techLogConn{}
	w := NewClickHouseWriter(c, BatchConfig{MaxSize: 10, FlushTimeout: 3600000})
	record := &domain.TechLogRecord{Timestamp: time.Now(), Name: "DBPOSTGRS", RawLine: "the raw line", SQL: "SELECT 1", Rows: 7}
	if err := w.WriteTechLog(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	list := regexp.MustCompile(`(?s)\((.*)\)`).FindStringSubmatch(c.query)
	if list == nil {
		t.Fatalf("INSERT names no columns: %q", c.query)
	}
	columns := strings.FieldsFunc(list[1], func(r rune) bool { return strings.ContainsRune(", \t\n", r) })
	if len(c.rows) != 1 || len(columns) != len(c.rows[0]) {
		t.Fatalf("%d columns, rows %d", len(columns), len(c.rows))
	}
	value := map[string]any{}
	for i, name := range columns {
		value[name] = c.rows[0][i]
	}
	for name, want := range map[string]any{"raw_line": "the raw line", "sql": "SELECT 1", "plan_sql_text": "", "rows": uint64(7)} {
		if value[name] != want {
			t.Errorf("%s = %v, want %v", name, value[name], want)
		}
	}
	for _, name := range schemaColumns(t) {
		if _, ok := value[name]; !ok {
			t.Errorf("column %s of the schema is not written", name)
		}
		delete(value, name)
	}
	for name := range value {
		t.Errorf("column %s is not in the schema", name)
	}
}
