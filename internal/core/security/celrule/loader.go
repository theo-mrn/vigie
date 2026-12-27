package celrule

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type ruleFileWrapper struct {
	Rules []RuleSpec `yaml:"rules"`
}

// LoadFiles reads custom CEL rule specifications from YAML files, directories
// or glob patterns (with optional ~/ expansion). Each file may contain either
// a top-level list of RuleSpec items or a mapping with a `rules:` key.
func LoadFiles(paths []string) ([]RuleSpec, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	files, err := expandRulePaths(paths)
	if err != nil {
		return nil, err
	}
	var out []RuleSpec
	for _, f := range files {
		specs, err := loadRuleFile(f)
		if err != nil {
			return nil, fmt.Errorf("load rule file %s: %w", f, err)
		}
		out = append(out, specs...)
	}
	return out, nil
}

func expandRulePaths(paths []string) ([]string, error) {
	var files []string
	seen := map[string]bool{}
	add := func(p string) {
		abs, err := filepath.Abs(p)
		if err == nil {
			p = abs
		}
		if !seen[p] {
			seen[p] = true
			files = append(files, p)
		}
	}
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("expand %q: %w", raw, err)
			}
			p = filepath.Join(home, p[2:])
		}
		matches, err := filepath.Glob(p)
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", raw, err)
		}
		if len(matches) == 0 {
			if _, statErr := os.Stat(p); statErr != nil {
				return nil, fmt.Errorf("rule path %q: %w", raw, statErr)
			}
			matches = []string{p}
		}
		slices.Sort(matches)
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil {
				return nil, fmt.Errorf("stat %q: %w", m, err)
			}
			if !info.IsDir() {
				add(m)
				continue
			}
			entries, err := os.ReadDir(m)
			if err != nil {
				return nil, fmt.Errorf("read dir %q: %w", m, err)
			}
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".yaml" || ext == ".yml" {
					add(filepath.Join(m, e.Name()))
				}
			}
		}
	}
	return files, nil
}

func loadRuleFile(path string) ([]RuleSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil, nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, nil
	}
	node := root.Content[0]
	switch node.Kind {
	case yaml.SequenceNode:
		var specs []RuleSpec
		if err := node.Decode(&specs); err != nil {
			return nil, err
		}
		return specs, nil
	case yaml.MappingNode:
		var wrap ruleFileWrapper
		if err := node.Decode(&wrap); err != nil {
			return nil, err
		}
		return wrap.Rules, nil
	default:
		return nil, fmt.Errorf("expected YAML list or mapping with rules:, got node kind %d", node.Kind)
	}
}
