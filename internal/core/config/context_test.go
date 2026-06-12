package config

import (
	"reflect"
	"strings"
	"sync"
	"testing"
)

func ptr(b bool) *bool { return &b }

func TestContextPolicy(t *testing.T) {
	cfg := Default()
	cfg.Contexts = map[string]ContextConfig{
		"prod-eu":                     {Protected: ptr(true), Labels: map[string]string{"team": "core"}},
		"kind-*":                      {Labels: map[string]string{"env": "dev", "tier": "local"}},
		"kind-prod-*":                 {Labels: map[string]string{"env": "prod"}},
		"kind-prod-x":                 {Labels: map[string]string{"env": "staging"}, ReadOnly: ptr(true)},
		"staging-*":                   {ReadOnly: ptr(true), Protected: ptr(true)},
		"staging-b*":                  {ReadOnly: ptr(false)},
		"staging-a*":                  {Protected: ptr(false)},
		"ro-?":                        {ReadOnly: ptr(true)},
		"arn:aws:eks:*:cluster/prod*": {Protected: ptr(true)},
		"prd-*":                       {Labels: map[string]string{"env": "Production"}},
		"prd-safe":                    {Labels: map[string]string{"env": "qa"}},
	}
	tests := []struct {
		name string
		want ContextSettings
	}{
		{"unknown", ContextSettings{Labels: map[string]string{}}},
		{"prod-eu", ContextSettings{Labels: map[string]string{"team": "core"}, Protected: true}},
		{"kind-dev", ContextSettings{Labels: map[string]string{"env": "dev", "tier": "local"}}},
		// longer pattern wins on conflicts, other labels are merged
		{"kind-prod-1", ContextSettings{Labels: map[string]string{"env": "prod", "tier": "local"}, Protected: true}},
		// exact name wins over every glob
		{"kind-prod-x", ContextSettings{Labels: map[string]string{"env": "staging", "tier": "local"}, ReadOnly: true}},
		{"staging-c", ContextSettings{Labels: map[string]string{}, ReadOnly: true, Protected: true}},
		// a more specific pattern can explicitly turn a flag off
		{"staging-b1", ContextSettings{Labels: map[string]string{}, ReadOnly: false, Protected: true}},
		{"staging-a1", ContextSettings{Labels: map[string]string{}, ReadOnly: true, Protected: false}},
		{"ro-1", ContextSettings{Labels: map[string]string{}, ReadOnly: true}},
		{"ro-12", ContextSettings{Labels: map[string]string{}}},
		// '*' spans '/' in EKS ARNs
		{"arn:aws:eks:eu-west-1:123:cluster/prod-main", ContextSettings{Labels: map[string]string{}, Protected: true}},
		// env=production (any case) protects
		{"prd-1", ContextSettings{Labels: map[string]string{"env": "Production"}, Protected: true}},
		{"prd-safe", ContextSettings{Labels: map[string]string{"env": "qa"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cfg.Context(tt.name)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Context(%q) = %+v, want %+v", tt.name, got, tt.want)
			}
			labels, protected, readOnly := cfg.ContextPolicy()(tt.name)
			if !reflect.DeepEqual(labels, tt.want.Labels) || protected != tt.want.Protected || readOnly != tt.want.ReadOnly {
				t.Fatalf("ContextPolicy(%q) = %v %v %v", tt.name, labels, protected, readOnly)
			}
		})
	}
}

func TestContextLabelsAreCopies(t *testing.T) {
	cfg := Default()
	cfg.Contexts["a"] = ContextConfig{Labels: map[string]string{"env": "dev"}}
	cfg.Context("a").Labels["env"] = "prod"
	if cfg.Contexts["a"].Labels["env"] != "dev" {
		t.Fatal("Context returned the config's own map")
	}
}

func TestContextNilConfig(t *testing.T) {
	var c *Config
	if s := c.Context("x"); s.Protected || s.ReadOnly || s.Labels == nil {
		t.Fatalf("got %+v", s)
	}
}

func TestLiveFollowsReloads(t *testing.T) {
	var zero Live
	if zero.Get() == nil || zero.Context("x").Protected {
		t.Fatal("zero Live must hold defaults")
	}
	l := NewLive(nil)
	policy := l.ContextPolicy()
	if _, protected, _ := policy("prod"); protected {
		t.Fatal("unexpected protection")
	}
	cfg := Default()
	cfg.Contexts["prod"] = ContextConfig{Protected: ptr(true)}
	l.Set(cfg)
	if _, protected, _ := policy("prod"); !protected {
		t.Fatal("policy did not follow Set")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 100 {
				if i%2 == 0 {
					l.Set(cfg)
				} else {
					_, _, _ = policy("prod")
				}
			}
		})
	}
	wg.Wait()
}

func TestRenderArgs(t *testing.T) {
	c := CommandPlugin{
		ID: "x",
		Args: []string{
			"-n", "{{.Namespace}}", "{{.Name}}; rm -rf /", "{{.Labels.app}}",
			"{{range $i, $s := .Selection}}{{if $i}},{{end}}{{$s.Name}}{{end}}", "{{.Kind}}@{{.Context}}",
		},
	}
	got, err := c.RenderArgs(TemplateData{
		Context: "kind-a", Namespace: "ns", Name: "web", Kind: "pods",
		Labels:    map[string]string{"app": "web"},
		Selection: []TemplateRef{{Name: "a"}, {Name: "b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-n", "ns", "web; rm -rf /", "web", "a,b", "pods@kind-a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
	bad := CommandPlugin{ID: "y", Args: []string{"{{.Nope}}"}}
	if _, err := bad.RenderArgs(TemplateData{}); err == nil || !strings.Contains(err.Error(), "unknown variable") {
		t.Fatalf("got %v", err)
	}
	if mode := (CommandPlugin{}).EffectiveMode(); mode != ModeForeground {
		t.Fatalf("EffectiveMode = %q", mode)
	}
}

func TestArgTemplateVariables(t *testing.T) {
	tests := []struct {
		arg string
		ok  bool
	}{
		{"plain", true},
		{"{{.Context}}", true},
		{"{{.Labels.app}}", true},
		{`{{index .Labels "app"}}`, true},
		{"{{with .Labels}}{{.app}}{{end}}", true},
		{"{{range .Selection}}{{.Name}}{{else}}{{.Name}}{{end}}", true},
		{"{{if .Name}}{{.Name}}{{else}}{{.Namespace}}{{end}}", true},
		{"{{$.Name}}", true},
		{"{{$x := .Name}}{{$x}}", true},
		{"{{.Token}}", false},
		{"{{if .Name}}{{.Env}}{{end}}", false},
		{"{{range .Selection}}{{$.Secret}}{{end}}", false},
		{"{{with .Nope}}x{{end}}", false},
		{"{{range .Selection}}x{{else}}{{.Bad}}{{end}}", false},
		{"{{printf \"%s\" .Bad}}", false},
		{`{{define "t"}}{{.Bad}}{{end}}`, false},
		{"{{.Name", false},
		{"{{nofunc .Name}}", false},
	}
	for _, tt := range tests {
		_, err := parseArgTemplate(tt.arg)
		if (err == nil) != tt.ok {
			t.Errorf("parseArgTemplate(%q) err = %v, want ok=%v", tt.arg, err, tt.ok)
		}
	}
	if len(TemplateVars()) != 6 {
		t.Fatal("TemplateVars")
	}
}
