package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/security/celrule"
)

// errConfigExists is returned by `config init` when the file already exists
// and --force was not given.
var errConfigExists = errors.New("config file already exists (use --force to overwrite)")

// newConfigCmd builds `vigie config …`. The file is resolved like the TUI
// does (configPath): --config, then ~/.config/vigie/config.yaml when it
// exists and $XDG_CONFIG_HOME is unset, then the XDG default.
func newConfigCmd(o *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Create, locate, validate and show the configuration file",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newConfigInitCmd(o), newConfigPathCmd(o), newConfigValidateCmd(o), newConfigViewCmd(o))
	return cmd
}

func newConfigInitCmd(o *options) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write a commented config file with the default values",
		Long: "Write a commented config file whose active values are the defaults.\n" +
			"The file is created with mode 0600 (its directory 0700) and is never\n" +
			"overwritten unless --force is given.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := configPath(o.configFile)
			if err := writeConfigFile(path, []byte(config.Example()), force); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s\n", path)
			return err
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}

func newConfigPathCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "path",
		Short: "Print the path of the config file Vigie reads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), configPath(o.configFile))
			return err
		},
	}
}

func newConfigValidateCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "validate [file]",
		Short: "Check a config file and report every problem with its line and key",
		Long: "Check a config file (default: the one Vigie reads; \"-\" reads stdin).\n" +
			"Every problem is printed as file:line:col: key: message, and the\n" +
			"command exits with a non-zero status when the file is invalid.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := configPath(o.configFile)
			if len(args) == 1 {
				path = args[0]
			}
			return validateConfig(cmd.InOrStdin(), cmd.OutOrStdout(), path)
		},
	}
}

func newConfigViewCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "view",
		Short: "Print the effective configuration (file merged with the defaults) as YAML",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := configPath(o.configFile)
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			state := "present"
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				state = "absent: built-in defaults"
			}
			out, err := marshalConfig(cfg)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "# Effective configuration — %s (%s)\n%s", path, state, out)
			return err
		},
	}
}

// checkRuleFiles reads and compiles the rule files, which Vigie would only
// report in its log.
func checkRuleFiles(s config.Security) error {
	specs, err := celrule.LoadFiles(s.RuleFiles)
	if err != nil || len(specs) == 0 {
		return err
	}
	_, err = celrule.Compile(specs, s.ExcludeNamespaces, s.DisabledRules)
	return err
}

// writeConfigFile writes data to path with mode 0600, creating the parent
// directory with mode 0700. Without force an existing file is an error;
// with force the file is replaced atomically.
func writeConfigFile(path string, data []byte, force bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if !force {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s: %w", path, errConfigExists)
		}
		if err != nil {
			return fmt.Errorf("create config: %w", err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("write config: %w", err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("write config: %w", err)
		}
		return nil
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml") // created 0600
	if err != nil {
		return fmt.Errorf("create config: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// validateConfig parses the file at path ("-" = stdin) and prints every
// problem on its own line. It returns an error when the file is invalid or
// cannot be read.
func validateConfig(stdin io.Reader, out io.Writer, path string) error {
	var (
		data []byte
		err  error
		name = path
	)
	if path == "-" {
		name = "<stdin>"
		data, err = io.ReadAll(io.LimitReader(stdin, config.MaxFileSize+1))
	} else {
		data, err = readLimited(path)
	}
	if err != nil {
		return err
	}
	if len(data) > config.MaxFileSize {
		return fmt.Errorf("%s: file larger than %d bytes", name, config.MaxFileSize)
	}
	cfg, perr := config.Parse(data, name)
	if perr == nil {
		if err := checkRuleFiles(cfg.Security); err != nil {
			return fmt.Errorf("%s: security.ruleFiles: %w", name, err)
		}
		_, err := fmt.Fprintf(out, "%s: OK\n", name)
		return err
	}
	var list config.ErrorList
	if !errors.As(perr, &list) {
		return perr
	}
	for _, e := range list {
		if _, err := fmt.Fprintln(out, e.Error()); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s: %d problem(s) found", name, len(list))
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, config.MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return data, nil
}

// marshalConfig renders cfg as YAML in the order of the struct fields, with
// durations written the way the config file expects them ("5m0s").
func marshalConfig(cfg *config.Config) ([]byte, error) {
	doc := &yaml.Node{Kind: yaml.DocumentNode}
	n, err := toYAMLNode(reflect.ValueOf(cfg))
	if err != nil {
		return nil, err
	}
	doc.Content = []*yaml.Node{n}
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return []byte(b.String()), nil
}

var durationType = reflect.TypeFor[time.Duration]()

func toYAMLNode(v reflect.Value) (*yaml.Node, error) {
	if v.Type() == durationType {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: time.Duration(v.Int()).String()}, nil
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
		}
		return toYAMLNode(v.Elem())
	case reflect.Struct:
		m := &yaml.Node{Kind: yaml.MappingNode}
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			val, err := toYAMLNode(v.Field(i))
			if err != nil {
				return nil, err
			}
			m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, val)
		}
		return m, nil
	case reflect.Map:
		m := &yaml.Node{Kind: yaml.MappingNode}
		if v.Len() == 0 {
			m.Style = yaml.FlowStyle
		}
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		for _, k := range keys {
			kn, err := scalarNode(k)
			if err != nil {
				return nil, err
			}
			val, err := toYAMLNode(v.MapIndex(k))
			if err != nil {
				return nil, err
			}
			m.Content = append(m.Content, kn, val)
		}
		return m, nil
	case reflect.Slice, reflect.Array:
		s := &yaml.Node{Kind: yaml.SequenceNode}
		if v.Len() == 0 {
			s.Style = yaml.FlowStyle
		}
		for i := range v.Len() {
			val, err := toYAMLNode(v.Index(i))
			if err != nil {
				return nil, err
			}
			s.Content = append(s.Content, val)
		}
		return s, nil
	default:
		return scalarNode(v)
	}
}

func scalarNode(v reflect.Value) (*yaml.Node, error) {
	n := &yaml.Node{}
	if err := n.Encode(v.Interface()); err != nil {
		return nil, fmt.Errorf("encode %s: %w", v.Type(), err)
	}
	return n, nil
}
