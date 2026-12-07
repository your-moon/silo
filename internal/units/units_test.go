package units

import "testing"

func TestParseDockerSizes(t *testing.T) {
	for in, want := range map[string]int64{
		"0B": 0, "558.7MB": 558700000, "8.192kB": 8192, "5.663GB": 5663000000, "426.2kB": 426200, "1KiB": 1024, "3.85MB": 3850000,
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "N/A", "12", "abcMB"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
}

func TestHuman(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 3 << 30: "3.0 GiB", -2048: "-2.0 KiB"} {
		if got := Human(in); got != want {
			t.Errorf("Human(%d) = %q, want %q", in, got, want)
		}
	}
}
