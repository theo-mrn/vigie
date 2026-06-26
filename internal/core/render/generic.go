package render

import (
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// genericRenderer shows NAME and AGE for any object, typed or unstructured.
// For unstructured objects the row health comes from status conditions and
// status.phase (see unstructuredHealth).
type genericRenderer struct{}

// Columns implements Renderer.
func (genericRenderer) Columns() []Column { return genericColumns() }

func genericColumns() []Column { return []Column{nameColumn(), ageColumn()} }

// Row implements Renderer.
func (genericRenderer) Row(obj runtime.Object, now time.Time) Row {
	m, ok := accessor(obj)
	if !ok {
		return Row{Cells: []Cell{Text("?"), Text("?")}}
	}
	row := baseRow(m, 2)
	row.Cells = append(row.Cells, Text(m.GetName()), ageCell(row.Created, now))
	if u, ok := obj.(*unstructured.Unstructured); ok {
		row.Health = unstructuredHealth(u.Object)
	}
	return row
}

// Details implements Renderer.
func (genericRenderer) Details(obj runtime.Object) Details { return genericDetails(obj) }

// genericDetails shows metadata, plus status (phase, conditions) for
// unstructured objects.
func genericDetails(obj runtime.Object) Details {
	m, ok := accessor(obj)
	if !ok {
		return Details{}
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)
	if u, ok := obj.(*unstructured.Unstructured); ok {
		b.add(unstructuredStatusSections(u.Object)...)
	}
	return b.details()
}

// FormatAge formats the age of an object the way kubectl does ("3d", "5h12m").
// A zero time gives "<unknown>". It produces exactly the output of
// k8s.io/apimachinery/pkg/util/duration.HumanDuration with a single
// allocation, since it runs for every visible row on every tick.
func FormatAge(created, now time.Time) string {
	if created.IsZero() {
		return "<unknown>"
	}
	return humanDuration(now.Sub(created))
}

// humanDuration is an allocation-light port of duration.HumanDuration.
func humanDuration(d time.Duration) string {
	var buf [16]byte
	b := buf[:0]
	unit := func(v int, u byte) {
		b = strconv.AppendInt(b, int64(v), 10)
		b = append(b, u)
	}
	// Allow deviation no more than 2 seconds(excluded) to tolerate machine
	// time inconsistence, it can be considered as almost now.
	if seconds := int(d.Seconds()); seconds < -1 {
		return "<invalid>"
	} else if seconds < 0 {
		return "0s"
	} else if seconds < 60*2 {
		unit(seconds, 's')
		return string(b)
	}
	minutes := int(d / time.Minute)
	if minutes < 10 {
		unit(minutes, 'm')
		if s := int(d/time.Second) % 60; s != 0 {
			unit(s, 's')
		}
		return string(b)
	} else if minutes < 60*3 {
		unit(minutes, 'm')
		return string(b)
	}
	hours := int(d / time.Hour)
	switch {
	case hours < 8:
		unit(hours, 'h')
		if m := int(d/time.Minute) % 60; m != 0 {
			unit(m, 'm')
		}
	case hours < 48:
		unit(hours, 'h')
	case hours < 24*8:
		unit(hours/24, 'd')
		if h := hours % 24; h != 0 {
			unit(h, 'h')
		}
	case hours < 24*365*2:
		unit(hours/24, 'd')
	case hours < 24*365*8:
		unit(hours/24/365, 'y')
		if dy := (hours / 24) % 365; dy != 0 {
			unit(dy, 'd')
		}
	default:
		unit(hours/24/365, 'y')
	}
	return string(b)
}
