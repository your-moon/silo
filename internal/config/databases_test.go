package config

import "testing"

func TestDatabasesDefaultsAndOverrides(t *testing.T) {
	s, err := Default().PostgresOrDefault()
	if err != nil || s.Image != "postgres:18" || s.TmpfsBytes != 4<<30 || s.MaxTemplates != 8 || s.MaxLeases != 32 || s.Port != 54329 {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	c, err := Parse([]byte("databases:\n  postgres:\n    image: postgres:17\n    tmpfs_size: 2GiB\n    max_templates: 3\n    max_leases: 5\n    port: 55000\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	s, _ = c.PostgresOrDefault()
	if s.Image != "postgres:17" || s.TmpfsBytes != 2<<30 || s.MaxTemplates != 3 || s.MaxLeases != 5 || s.Port != 55000 {
		t.Fatalf("%+v", s)
	}
}

func TestDatabasesRejectBadValues(t *testing.T) {
	for _, y := range []string{
		"databases:\n  postgres:\n    tmpfs_size: lots\n",
		"databases:\n  postgres:\n    tmpfs_size: 10MiB\n",
		"databases:\n  postgres:\n    max_templates: -1\n",
		"databases:\n  postgres:\n    prot: 1\n", // a typo in a fleet file must not be ignored
	} {
		if _, err := Parse([]byte(y), true); err == nil {
			t.Errorf("accepted %q", y)
		}
	}
}
