package views

import "testing"

func TestCallFailure(t *testing.T) {
	for _, c := range []struct{ words, service, want string }{
		{"FATAL cannot connect to postgres:5432: connection refused", "postgres", "refused"},
		{"dial tcp: lookup db on 10.0.0.10:53: no such host", "db", "not found"},
		{"redis.shop.svc: i/o timeout", "redis", "timeout"},
		{"connection refused", "postgres", ""},                // which one is unknown
		{"postgres-exporter: refused", "postgres", ""},        // another name
		{"postgres: password authentication", "postgres", ""}, // it answered
	} {
		if got := callFailure(c.words, c.service); got != c.want {
			t.Errorf("callFailure(%q, %q) = %q, want %q", c.words, c.service, got, c.want)
		}
	}
}

func TestTelling(t *testing.T) {
	for _, c := range []struct {
		lines []string
		want  string
	}{
		{[]string{"starting", "FATAL no database", "bye"}, "FATAL no database"},
		{[]string{"starting", "bye", ""}, "bye"},
		{[]string{"unable to retrieve container logs for containerd://91b8"}, ""},
		{nil, ""},
	} {
		if got := telling(c.lines); got != c.want {
			t.Errorf("telling(%q) = %q, want %q", c.lines, got, c.want)
		}
	}
}
