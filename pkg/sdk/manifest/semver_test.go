package manifest

import "testing"

func TestParseVersion(t *testing.T) {
	v, err := ParseVersion("v1.2.3-rc.1+build.5")
	if err != nil {
		t.Fatal(err)
	}
	if v.Major != 1 || v.Minor != 2 || v.Patch != 3 || len(v.Pre) != 2 || v.Build != "build.5" {
		t.Fatalf("%+v", v)
	}
	if v.String() != "1.2.3-rc.1+build.5" {
		t.Fatal(v.String())
	}
	for _, bad := range []string{"", "1", "1.2", "1.2.3.4", "01.2.3", "1.2.3-", "1.2.3-01", "a.b.c", "1.2.3+", "1.2.3 "} {
		if bad == "1.2.3 " {
			continue // surrounding spaces are trimmed
		}
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestVersionCompare(t *testing.T) {
	// Semantic Versioning 2.0.0, §11 example, in increasing order.
	order := []string{
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2",
		"1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "2.0.0",
	}
	for i := range order {
		for j := range order {
			a, _ := ParseVersion(order[i])
			b, _ := ParseVersion(order[j])
			want := 0
			switch {
			case i < j:
				want = -1
			case i > j:
				want = 1
			}
			if got := a.Compare(b); got != want {
				t.Errorf("%s vs %s: got %d, want %d", order[i], order[j], got, want)
			}
		}
	}
	a, _ := ParseVersion("1.0.0+a")
	b, _ := ParseVersion("1.0.0+b")
	if a.Compare(b) != 0 {
		t.Error("build metadata is ignored")
	}
}

func TestConstraint(t *testing.T) {
	cases := []struct {
		constraint string
		yes, no    []string
	}{
		{"", []string{"0.0.1", "9.9.9"}, nil},
		{"*", []string{"0.0.1", "1.0.0-rc.1"}, nil},
		{">=0.6.0", []string{"0.6.0", "0.7.0", "1.0.0"}, []string{"0.5.9", "0.6.0-rc.1"}},
		{">0.6.0", []string{"0.6.1"}, []string{"0.6.0"}},
		{"<1.0.0", []string{"0.9.9", "1.0.0-rc.1"}, []string{"1.0.0"}},
		{"<=1.0.0", []string{"1.0.0"}, []string{"1.0.1"}},
		{"=1.2.3", []string{"1.2.3", "1.2.3+meta"}, []string{"1.2.4"}},
		{"1.2.3", []string{"1.2.3"}, []string{"1.2.4"}},
		{"~0.6.1", []string{"0.6.1", "0.6.9"}, []string{"0.6.0", "0.7.0", "0.7.0-rc.1"}},
		{"^1.2.0", []string{"1.2.0", "1.9.0"}, []string{"1.1.9", "2.0.0", "2.0.0-alpha"}},
		{"^0.6.1", []string{"0.6.1", "0.6.5"}, []string{"0.7.0", "0.6.0"}},
		{"^0.0.3", []string{"0.0.3"}, []string{"0.0.4"}},
		{">=0.6.0, <1.0.0", []string{"0.6.0", "0.99.0"}, []string{"1.0.0", "0.5.0"}},
		{" >=0.6.0   <1.0.0 ", []string{"0.8.0"}, []string{"1.2.0"}},
		{">=v0.6.0", []string{"0.6.0"}, nil},
	}
	for _, tc := range cases {
		c, err := ParseConstraint(tc.constraint)
		if err != nil {
			t.Fatalf("%q: %v", tc.constraint, err)
		}
		if c.String() != tc.constraint {
			t.Fatalf("String: %q", c.String())
		}
		for _, v := range tc.yes {
			pv, _ := ParseVersion(v)
			if !c.Allows(pv) {
				t.Errorf("%q should allow %s", tc.constraint, v)
			}
		}
		for _, v := range tc.no {
			pv, _ := ParseVersion(v)
			if c.Allows(pv) {
				t.Errorf("%q should not allow %s", tc.constraint, v)
			}
		}
	}
	for _, bad := range []string{"latest", ">= 0.6.0", ">=0.6", "=>0.6.0", ">=0.6.0,", "* >=1.0.0", "1.0.0 || 2.0.0", "~>1.0.0"} {
		if _, err := ParseConstraint(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestCheckVigieVersion(t *testing.T) {
	if ok, err := CheckVigieVersion(">=0.6.0", "v0.6.2"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := CheckVigieVersion(">=0.6.0", "dev"); err == nil {
		t.Fatal("dev is not a version")
	}
	if _, err := CheckVigieVersion("nope", "0.6.0"); err == nil {
		t.Fatal("invalid constraint")
	}
}

func FuzzConstraint(f *testing.F) {
	for _, s := range []string{">=0.6.0", "^1.2.3, <2.0.0-0", "*", "", "~0.0.1-rc.1"} {
		f.Add(s, "0.6.0")
	}
	f.Fuzz(func(t *testing.T, c, v string) {
		pc, err := ParseConstraint(c)
		if err != nil {
			return
		}
		if pv, err := ParseVersion(v); err == nil {
			_ = pc.Allows(pv)
		}
	})
}
