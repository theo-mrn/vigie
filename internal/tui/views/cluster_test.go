package views

import "testing"

func TestClusterFormats(t *testing.T) {
	const gi = 1 << 30
	for _, c := range []struct {
		used, total int64
		want        string
	}{
		{7_840_000_000, 12 * gi, "7.3 / 12Gi"},
		{104 * gi, 200 * gi, "104 / 200Gi"},
		{512 << 20, 900 << 20, "512 / 900Mi"},
		{3 << 40, 4 << 40, "3 / 4Ti"},
	} {
		if got := formatBytesPair(c.used, c.total); got != c.want {
			t.Errorf("formatBytesPair(%d, %d) = %q, want %q", c.used, c.total, got, c.want)
		}
	}
	if got := formatCores(2100, 6000); got != "2.1 / 6 cores" {
		t.Errorf("formatCores = %q", got)
	}
	if got := formatCores(500, 1500); got != "0.5 / 1.5 cores" {
		t.Errorf("formatCores = %q", got)
	}
}

func TestClusterThresholds(t *testing.T) {
	for _, c := range []struct {
		p, warn float64
		want    string
	}{
		{79, usageWarnPct, "ok"}, {80, usageWarnPct, "warn"}, {84, diskWarnPct, "ok"},
		{88, diskWarnPct, "warn"}, {95, diskWarnPct, "bad"}, {96, usageWarnPct, "bad"},
	} {
		got := map[int]string{1: "ok", 2: "warn", 3: "bad"}[int(pctHealth(c.p, c.warn))]
		if got != c.want {
			t.Errorf("pctHealth(%v, %v) = %s, want %s", c.p, c.warn, got, c.want)
		}
	}
}

func TestLayoutNodesFits(t *testing.T) {
	for _, iw := range []int{40, 60, 80, 96, 122, 160, 220} {
		for _, nameW := range []int{8, 18, 23, 40} {
			checkNodeLayout(t, iw, nameW)
		}
	}
	if lay := layoutNodes(122, 13, 18); lay.spark == 0 || lay.barW != 10 {
		t.Errorf("wide table without trends: %+v", lay)
	}
	if lay := layoutNodes(60, 13, 18); lay.spark != 0 {
		t.Errorf("narrow table with trends: %+v", lay)
	}
	// Whole names come before trends: kind's "vigie-dev-control-plane"
	// (23 columns) at the e2e width.
	if lay := layoutNodes(134, 13, 23); lay.name < 23 {
		t.Errorf("node names cut to keep the trends: %+v", lay)
	}
	// When a whole name cannot fit, the layout still keeps 14 columns.
	if lay := layoutNodes(60, 13, 40); lay.name < 14 {
		t.Errorf("name column below the minimum: %+v", lay)
	}
}

// checkNodeLayout checks the node table fills iw exactly, without overflow.
func checkNodeLayout(t *testing.T, iw, nameW int) {
	t.Helper()
	lay := layoutNodes(iw, 13, nameW)
	w := clusterGutter + lay.name + clusterColGap + 8 + 3*(clusterColGap+gaugeWidth(lay.barW))
	if lay.roles > 0 {
		w += clusterColGap + lay.roles
	}
	if lay.spark > 0 {
		w += 2 * (clusterColGap + lay.spark)
	}
	if iw >= 60 && w != iw {
		t.Errorf("iw=%d nameW=%d: the columns take %d cells (%+v)", iw, nameW, w, lay)
	}
	if w > iw && iw >= 60 {
		t.Errorf("iw=%d nameW=%d: overflow %+v", iw, nameW, lay)
	}
}
