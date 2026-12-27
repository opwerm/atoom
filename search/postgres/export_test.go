package postgres

import "testing"

// PlannerSettings is the setting enable_sort of every free connection that reads.
func (d *Driver) PlannerSettings(t testing.TB) (out []string) {
	t.Helper()
	all := d.db.reader.AcquireAllIdle(t.Context())
	if len(all) == 0 {
		t.Fatal("no connection")
	}
	for _, c := range all {
		var v string
		if err := c.QueryRow(t.Context(), `show enable_sort`).Scan(&v); err != nil {
			t.Error(err)
		}
		out = append(out, v)
		c.Release()
	}
	return out
}
