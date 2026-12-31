package permission

import "testing"

func TestHas(t *testing.T) {
	for _, c := range []struct {
		roles      []string
		permission string
		want       bool
	}{
		{[]string{"admin"}, LogsRead, true},
		{[]string{"editor", "admin"}, LogsRead, true},
		{[]string{"editor", "Admin", "admin2", ""}, LogsRead, false},
		{nil, LogsRead, false},
		{[]string{"logs:read"}, LogsRead, false},
		{[]string{"admin"}, "logs:write", false},
		{[]string{"admin"}, "", false},
	} {
		if got := Has(c.roles, c.permission); got != c.want {
			t.Errorf("Has(%q, %q) = %v", c.roles, c.permission, got)
		}
	}
}
