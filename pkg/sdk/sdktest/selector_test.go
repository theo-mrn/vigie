package sdktest

import "testing"

func TestMatchLabels(t *testing.T) {
	labels := map[string]string{"app": "falco", "tier": "node"}
	for selector, want := range map[string]bool{
		"":                                     true,
		"app=falco":                            true,
		"app==falco,tier=node":                 true,
		"app!=falco":                           false,
		"app,!role":                            true,
		"role":                                 false,
		"app in (falco,tetragon)":              true,
		"app in ( tetragon , falco ), tier":    true,
		"app in (tetragon)":                    false,
		"tier=node,app in (falco),role":        false,
		"app notin (tetragon)":                 true,
		"role notin (a,b)":                     true,
		"app notin (falco,tetragon),tier=node": false,
	} {
		if got, err := matchLabels(selector, labels); err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", selector, got, err, want)
		}
	}
	if _, err := matchLabels("app within (a)", labels); err == nil {
		t.Error("accepted an invalid selector")
	}
}
