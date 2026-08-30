package enginetest

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func col(id, title string, minW, flex int) render.Column {
	return render.Column{ID: id, Title: title, MinWidth: minW, Flex: flex, Source: contrib.Builtin}
}

func right(c render.Column) render.Column { c.Align = render.AlignRight; return c }
func wide(c render.Column) render.Column  { c.Wide = true; return c }

func ageCol() render.Column {
	c := col("age", "AGE", 5, 0)
	c.Align = render.AlignRight
	c.Type = render.ColumnAge
	return c
}

func lastSeenCol() render.Column {
	c := col("lastSeen", "LAST SEEN", 9, 0)
	c.Align = render.AlignRight
	c.Type = render.ColumnAge
	return c
}

func genericColumns() []render.Column {
	return []render.Column{col("name", "NAME", 20, 3), ageCol()}
}

// PodColumns are the columns of the pod list.
func PodColumns() []render.Column {
	vulns := wide(col("trivy.vulns", "VULNS", 7, 0))
	vulns.Source = contrib.Plugin("trivy")
	return []render.Column{
		col("name", "NAME", 20, 4),
		col("ready", "READY", 5, 0),
		col("status", "STATUS", 17, 1),
		right(col("restarts", "RESTARTS", 12, 0)),
		wide(col("ip", "IP", 13, 0)),
		wide(col("node", "NODE", 10, 1)),
		vulns,
		ageCol(),
	}
}

func deploymentColumns() []render.Column {
	return []render.Column{
		col("name", "NAME", 20, 3),
		col("ready", "READY", 6, 0),
		right(col("upToDate", "UP-TO-DATE", 10, 0)),
		right(col("available", "AVAILABLE", 9, 0)),
		wide(col("containers", "CONTAINERS", 10, 1)),
		wide(col("images", "IMAGES", 20, 2)),
		wide(col("selector", "SELECTOR", 12, 1)),
		ageCol(),
	}
}

func statefulSetColumns() []render.Column {
	return []render.Column{col("name", "NAME", 20, 3), col("ready", "READY", 6, 0), wide(col("images", "IMAGES", 20, 2)), ageCol()}
}

func serviceColumns() []render.Column {
	return []render.Column{
		col("name", "NAME", 18, 3),
		col("type", "TYPE", 12, 0),
		col("clusterIP", "CLUSTER-IP", 13, 0),
		col("externalIP", "EXTERNAL-IP", 13, 0),
		col("ports", "PORTS", 12, 1),
		wide(col("selector", "SELECTOR", 14, 1)),
		ageCol(),
	}
}

func secretColumns() []render.Column {
	return []render.Column{col("name", "NAME", 22, 3), col("type", "TYPE", 22, 2), right(col("data", "DATA", 4, 0)), ageCol()}
}

func configMapColumns() []render.Column {
	return []render.Column{col("name", "NAME", 22, 3), right(col("data", "DATA", 4, 0)), ageCol()}
}

func nodeColumns() []render.Column {
	return []render.Column{
		col("name", "NAME", 16, 2),
		col("status", "STATUS", 12, 1),
		col("roles", "ROLES", 13, 0),
		col("version", "VERSION", 8, 0),
		wide(col("internalIP", "INTERNAL-IP", 12, 0)),
		wide(col("osImage", "OS-IMAGE", 18, 1)),
		ageCol(),
	}
}

func namespaceColumns() []render.Column {
	return []render.Column{col("name", "NAME", 20, 3), col("status", "STATUS", 10, 0), ageCol()}
}

func jobColumns() []render.Column {
	return []render.Column{col("name", "NAME", 22, 3), col("completions", "COMPLETIONS", 11, 0), col("status", "STATUS", 10, 0), col("duration", "DURATION", 8, 0), wide(col("images", "IMAGES", 20, 1)), ageCol()}
}

func cronJobColumns() []render.Column {
	return []render.Column{col("name", "NAME", 20, 3), col("schedule", "SCHEDULE", 12, 0), col("suspend", "SUSPEND", 7, 0), col("lastSchedule", "LAST SCHEDULE", 13, 0), ageCol()}
}

func eventListColumns() []render.Column {
	return []render.Column{
		lastSeenCol(),
		col("type", "TYPE", 7, 0),
		col("reason", "REASON", 16, 0),
		col("object", "OBJECT", 24, 1),
		col("message", "MESSAGE", 30, 3),
	}
}

func objectEventColumns() []render.Column {
	return []render.Column{
		lastSeenCol(),
		col("type", "TYPE", 7, 0),
		col("reason", "REASON", 14, 0),
		right(col("count", "COUNT", 5, 0)),
		col("message", "MESSAGE", 30, 3),
	}
}

func containerColumns() []render.Column {
	return []render.Column{
		col("name", "NAME", 14, 2),
		col("type", "TYPE", 4, 0),
		col("image", "IMAGE", 24, 3),
		col("ready", "READY", 5, 0),
		col("state", "STATE", 17, 1),
		right(col("restarts", "RESTARTS", 8, 0)),
		wide(col("ports", "PORTS", 10, 1)),
		ageCol(),
	}
}

func appColumns() []render.Column {
	c := []render.Column{col("name", "NAME", 18, 3), col("sync", "SYNC STATUS", 11, 0), col("health", "HEALTH", 11, 0), wide(col("revision", "REVISION", 10, 0)), ageCol()}
	for i := range c {
		c[i].Source = contrib.Builtin
	}
	return c
}

func serviceAccountColumns() []render.Column {
	return []render.Column{col("name", "NAME", 22, 3), right(col("secrets", "SECRETS", 7, 0)), ageCol()}
}

func healthForReady(ready, total int) render.Health {
	switch {
	case total == 0:
		return render.HealthDone
	case ready == total:
		return render.HealthOK
	case ready == 0:
		return render.HealthBad
	default:
		return render.HealthWarn
	}
}

// suffix returns a deterministic lowercase alphanumeric suffix of length n.
func suffix(name string, i, n int) string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s/%d", name, i)
	v := h.Sum64()
	b := make([]byte, n)
	for j := range b {
		b[j] = alphabet[v%uint64(len(alphabet))]
		v /= uint64(len(alphabet))
	}
	return string(b)
}

func genericYAML(ref resource.Ref, row render.Row) string {
	var b strings.Builder
	b.WriteString("apiVersion: v1\n")
	fmt.Fprintf(&b, "kind: %s\n", ref.Kind)
	b.WriteString("metadata:\n")
	fmt.Fprintf(&b, "  name: %s\n", row.Name)
	if row.Namespace != "" {
		fmt.Fprintf(&b, "  namespace: %s\n", row.Namespace)
	}
	fmt.Fprintf(&b, "  uid: %s\n", row.UID)
	fmt.Fprintf(&b, "  resourceVersion: \"%s\"\n", row.ResourceVersion)
	fmt.Fprintf(&b, "  creationTimestamp: \"%s\"\n", row.Created.UTC().Format("2006-01-02T15:04:05Z"))
	if len(row.Labels) > 0 {
		b.WriteString("  labels:\n")
		keys := make([]string, 0, len(row.Labels))
		for k := range row.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "    %s: %s\n", k, row.Labels[k])
		}
	}
	return b.String()
}

func genericDescribe(ref resource.Ref, o *Object) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Name:         %s\n", o.Row.Name)
	if o.Row.Namespace != "" {
		fmt.Fprintf(&b, "Namespace:    %s\n", o.Row.Namespace)
	}
	fmt.Fprintf(&b, "Kind:         %s\n", ref.Kind)
	fmt.Fprintf(&b, "Created:      %s\n", o.Row.Created.UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"))
	if len(o.Row.Labels) > 0 {
		keys := make([]string, 0, len(o.Row.Labels))
		for k := range o.Row.Labels {
			keys = append(keys, k+"="+o.Row.Labels[k])
		}
		sort.Strings(keys)
		fmt.Fprintf(&b, "Labels:       %s\n", strings.Join(keys, "\n              "))
	}
	for _, s := range o.Details.Sections {
		fmt.Fprintf(&b, "%s:\n", s.Title)
		for _, f := range s.Fields {
			fmt.Fprintf(&b, "  %-16s %s\n", f.Key+":", f.Value)
		}
	}
	b.WriteString("Events:\n")
	if len(o.Events) == 0 {
		b.WriteString("  <none>\n")
	}
	for _, e := range o.Events {
		var parts []string
		for _, c := range e.Cells[1:] {
			parts = append(parts, c.Text)
		}
		fmt.Fprintf(&b, "  %s\n", strings.Join(parts, "  "))
	}
	return b.String()
}
