package release

import "testing"

func TestCompare(t *testing.T) {
	order := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.9.0", "1.10.0", "2.0.0"}
	for i, a := range order {
		for j, b := range order {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got, ok := Compare(a, b); !ok || got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", a, b, got, want)
			}
		}
	}
	if _, ok := Compare("1.0.0", "2026-12-31"); ok {
		t.Error("a date was treated as semver")
	}
}

func TestChannelFor(t *testing.T) {
	for v, want := range map[string]string{"1.2.0": "stable", "1.2.0-rc.1": "rc", "1.2.0-RC1": "rc", "1.2.0-beta.3": "beta", "2026.12.31": "stable", "a1b2c3d": "stable", "1.2.3-1": "", "1.2.3-0.beta": ""} {
		if got := ChannelFor(v); got != want {
			t.Errorf("%s goes to %s, want %s", v, got, want)
		}
	}
}
