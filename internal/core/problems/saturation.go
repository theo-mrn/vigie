package problems

import (
	"strconv"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// saturation reports nodes running out of memory, CPU or disk, and volume
// claims nearly full (ADR 0010). It runs after nodes and pvcs: an object
// keeps its most severe problem, the first one found on a tie, so a
// NotReady node stays NotReady.
func (d *detector) saturation() {
	nodeUIDs := map[string]types.UID{}
	for _, n := range d.in.Nodes {
		nodeUIDs[n.Name] = n.UID
	}
	for name, u := range d.in.NodeUsage {
		r := ref(resource.Nodes, "", name, nodeUIDs[name])
		for _, p := range nodeSaturation(u) {
			p.Ref = r
			d.report(p)
		}
	}
	pvcUIDs := map[[2]string]types.UID{}
	for _, c := range d.in.PVCs {
		pvcUIDs[[2]string{c.Namespace, c.Name}] = c.UID
	}
	for _, v := range d.in.Volumes {
		if v.OnNodeDisk {
			continue // reported once, for the node
		}
		pct, ok := percent(v.UsedBytes, v.CapacityBytes)
		if !ok {
			continue
		}
		sev, hit := level(pct, VolumeWarnPercent, VolumeCriticalPercent)
		if !hit {
			continue
		}
		d.report(Problem{
			Ref:      ref(resource.PersistentVolumeClaims, v.Namespace, v.PVC, pvcUIDs[[2]string{v.Namespace, v.PVC}]),
			Severity: sev,
			Status:   "Volume " + itoa(pct) + "%",
			Message:  formatBytes(v.UsedBytes) + " of " + formatBytes(v.CapacityBytes) + " used",
		})
	}
}

// nodeSaturation lists the saturation problems of one node (Ref unset):
// memory, then disk, then CPU, so the first one wins on a tie.
func nodeSaturation(u NodeUsage) []Problem {
	var out []Problem
	if pct, ok := percent(u.MemoryBytes, u.MemAllocBytes); ok {
		if sev, hit := level(pct, NodeMemoryWarnPercent, NodeMemoryCriticalPercent); hit {
			out = append(out, Problem{Severity: sev, Status: "Memory " + itoa(pct) + "%",
				Message: formatBytes(u.MemoryBytes) + " of " + formatBytes(u.MemAllocBytes) + " allocatable used"})
		}
	}
	if pct, ok := percent(u.DiskUsedBytes, u.DiskCapacityBytes); ok {
		if sev, hit := level(pct, DiskWarnPercent, DiskCriticalPercent); hit {
			out = append(out, Problem{Severity: sev, Status: "Disk " + itoa(pct) + "%",
				Message: formatBytes(u.DiskUsedBytes) + " of " + formatBytes(u.DiskCapacityBytes) + " used on the root filesystem"})
		}
	}
	// A saturated CPU slows down, it breaks nothing: never critical.
	if pct, ok := percent(u.CPUAvgMilli, u.CPUAllocMilli); ok && pct >= NodeCPUWarnPercent {
		out = append(out, Problem{Severity: Warning, Status: "CPU " + itoa(pct) + "%",
			Message: formatCores(u.CPUAvgMilli) + " of " + formatCores(u.CPUAllocMilli) + " allocatable cores used (5-minute average)"})
	}
	return out
}

// percent is used in percent of total, rounded down; ok is false when
// either is unknown (zero or less).
func percent(used, total int64) (int64, bool) {
	if used <= 0 || total <= 0 {
		return 0, false
	}
	return used * 100 / total, true
}

// level is the severity of a fill percentage against its thresholds; hit
// is false below warn.
func level(pct, warn, critical int64) (Severity, bool) {
	switch {
	case pct >= critical:
		return Critical, true
	case pct >= warn:
		return Warning, true
	}
	return 0, false
}

// formatBytes is a binary size with at most one decimal: "11.2Gi", "12Gi".
func formatBytes(n int64) string {
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}
	if n < 1024 {
		return itoa(n) + "B"
	}
	v, unit := float64(n)/1024, units[0]
	for _, u := range units[1:] {
		if v < 1024 {
			break
		}
		v, unit = v/1024, u
	}
	return oneDecimal(v) + unit
}

// formatCores is a CPU amount in cores with at most one decimal: "3.7".
func formatCores(milli int64) string { return oneDecimal(float64(milli) / 1000) }

// oneDecimal formats v with one decimal, dropping a trailing ".0".
func oneDecimal(v float64) string {
	s := strconv.FormatFloat(v, 'f', 1, 64)
	if len(s) > 2 && s[len(s)-2:] == ".0" {
		s = s[:len(s)-2]
	}
	return s
}
