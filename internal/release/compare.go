package release

import (
	"cmp"
	"regexp"
	"strings"
)

var semverRe = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

// Compare orders two versions by semver precedence. ok is false if either is not semver, since
// slipway also accepts dates, hashes and anything else.
func Compare(a, b string) (order int, ok bool) {
	x, y := semverRe.FindStringSubmatch(a), semverRe.FindStringSubmatch(b)
	if x == nil || y == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		if c := compareNumbers(x[i], y[i]); c != 0 {
			return c, true
		}
	}
	if x[4] == "" || y[4] == "" { // 1.0.0-rc.1 comes before 1.0.0
		return cmp.Compare(btoi(x[4] == ""), btoi(y[4] == "")), true
	}
	p, q := strings.Split(x[4], "."), strings.Split(y[4], ".")
	for i := 0; i < min(len(p), len(q)); i++ {
		pn, qn := digits(p[i]), digits(q[i])
		c := 0
		switch {
		case pn && qn:
			c = compareNumbers(p[i], q[i])
		case pn != qn: // numbers come before words
			c = cmp.Compare(btoi(qn), btoi(pn))
		default:
			c = strings.Compare(p[i], q[i])
		}
		if c != 0 {
			return c, true
		}
	}
	return cmp.Compare(len(p), len(q)), true
}

// compareNumbers works on text so that no version number is too long.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

func digits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
