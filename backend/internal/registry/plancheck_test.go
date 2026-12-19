package registry

import (
	"strings"
	"testing"
)

// The retention prunes filter on the timestamp column alone, while the indexes
// that already existed for the read paths lead with device_id and so could not
// serve them. These assertions pin that the prunes stay index-backed: "SEARCH
// ... USING INDEX", never "SCAN <table>".
func TestPruneQueryPlansUseIndex(t *testing.T) {
	s := newTestStore(t)

	cases := []struct {
		query string
		table string
	}{
		{
			`EXPLAIN QUERY PLAN DELETE FROM device_state_timeline WHERE changed_at < datetime('now', '-24 hours')`,
			"device_state_timeline",
		},
		{
			`EXPLAIN QUERY PLAN DELETE FROM device_state_samples WHERE sampled_at < datetime('now', '-48 hours')`,
			"device_state_samples",
		},
	}

	for _, tc := range cases {
		rows, err := s.db.Query(tc.query)
		if err != nil {
			t.Fatalf("explain %s: %v", tc.table, err)
		}
		var detail string
		for rows.Next() {
			var b []byte
			if err := rows.Scan(new(int), new(int), new(int), &b); err != nil {
				rows.Close()
				t.Fatalf("scan plan for %s: %v", tc.table, err)
			}
			detail += string(b) + " "
		}
		rows.Close()

		if detail == "" {
			t.Fatalf("no query plan returned for %s", tc.table)
		}
		if strings.Contains(detail, "SCAN "+tc.table) {
			t.Errorf("%s prune does a full table scan: %s", tc.table, detail)
		}
		if !strings.Contains(detail, "USING INDEX") {
			t.Errorf("%s prune is not index-backed: %s", tc.table, detail)
		}
	}
}
