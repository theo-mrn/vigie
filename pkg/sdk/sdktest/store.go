package sdktest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// store is the fake cluster: full (unmasked) objects by kind/namespace/name.
type store struct {
	objects map[string]stored
	rv      int
	uid     int
}

type stored struct {
	ref     protocol.Ref
	content map[string]any
	rv      string
}

func newStore() *store { return &store{objects: map[string]stored{}} }

func key(kind, namespace, name string) string { return kind + "/" + namespace + "/" + name }

func (s *store) get(kind, namespace, name string) (stored, bool) {
	o, ok := s.objects[key(kind, namespace, name)]
	return o, ok
}

// put stores content, assigning a uid if missing and a new resourceVersion.
func (s *store) put(kind string, content map[string]any) (stored, error) {
	md, _ := content["metadata"].(map[string]any)
	if md == nil {
		md = map[string]any{}
		content["metadata"] = md
	}
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	if name == "" {
		return stored{}, protocol.NewError(protocol.CodeInvalidParams, "object without metadata.name")
	}
	if prev, ok := s.get(kind, ns, name); ok {
		md["uid"] = prev.ref.UID
	} else if uid, _ := md["uid"].(string); uid == "" {
		s.uid++
		md["uid"] = fmt.Sprintf("uid-%d", s.uid)
	}
	s.rv++
	rv := strconv.Itoa(s.rv)
	md["resourceVersion"] = rv
	uid, _ := md["uid"].(string)
	o := stored{ref: protocol.Ref{Kind: kind, Namespace: ns, Name: name, UID: uid}, content: content, rv: rv}
	s.objects[key(kind, ns, name)] = o
	return o, nil
}

func (s *store) remove(kind, namespace, name string) {
	delete(s.objects, key(kind, namespace, name))
}

func (s *store) list(kind, namespace string) []stored {
	var out []stored
	for _, o := range s.objects {
		if o.ref.Kind == kind && (namespace == "" || o.ref.Namespace == namespace) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ref.Namespace+"/"+out[i].ref.Name < out[j].ref.Namespace+"/"+out[j].ref.Name
	})
	return out
}

func (o stored) raw() json.RawMessage {
	b, _ := json.Marshal(o.content)
	return b
}

func (o stored) object() sdk.Object {
	return sdk.FromWire(protocol.Object{Ref: o.ref, ResourceVersion: o.rv, Raw: o.raw()})
}

func decodeContent(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "object must be a JSON object")
	}
	return m, nil
}

func deepCopy(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	out, _ := decodeContent(b)
	return out
}

// mergePatch applies an RFC 7386 JSON merge patch.
func mergePatch(target, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	tm, ok := target.(map[string]any)
	if !ok {
		tm = map[string]any{}
	}
	for k, v := range pm {
		if v == nil {
			delete(tm, k)
			continue
		}
		tm[k] = mergePatch(tm[k], v)
	}
	return tm
}

// setRequirement is a set-based requirement: "a in (b,c)", "a notin (b)".
var setRequirement = regexp.MustCompile(`^\s*(\S+)\s+(in|notin)\s*\(([^()]*)\)\s*(?:,|$)`)

// matchLabels evaluates a label selector: "a=b", "a==b", "a!=b", "a", "!a",
// "a in (b,c)", "a notin (b,c)", comma-separated.
func matchLabels(selector string, labels map[string]string) (bool, error) {
	if strings.TrimSpace(selector) == "" {
		return true, nil
	}
	for rest := selector; rest != ""; {
		if m := setRequirement.FindStringSubmatch(rest); m != nil {
			rest = rest[len(m[0]):]
			got, ok := labels[m[1]]
			in := ok && slices.ContainsFunc(strings.Split(m[3], ","), func(v string) bool { return strings.TrimSpace(v) == got })
			if in != (m[2] == "in") {
				return false, nil
			}
			continue
		}
		var req string
		req, rest, _ = strings.Cut(rest, ",")
		req = strings.TrimSpace(req)
		switch {
		case strings.Contains(req, "!="):
			k, v, _ := strings.Cut(req, "!=")
			if labels[strings.TrimSpace(k)] == strings.TrimSpace(v) {
				return false, nil
			}
		case strings.Contains(req, "=="):
			k, v, _ := strings.Cut(req, "==")
			if got, ok := labels[strings.TrimSpace(k)]; !ok || got != strings.TrimSpace(v) {
				return false, nil
			}
		case strings.Contains(req, "="):
			k, v, _ := strings.Cut(req, "=")
			if got, ok := labels[strings.TrimSpace(k)]; !ok || got != strings.TrimSpace(v) {
				return false, nil
			}
		case strings.HasPrefix(req, "!"):
			if _, ok := labels[strings.TrimPrefix(req, "!")]; ok {
				return false, nil
			}
		case req != "" && !strings.ContainsAny(req, " ()"):
			if _, ok := labels[req]; !ok {
				return false, nil
			}
		default:
			return false, protocol.Errorf(protocol.CodeInvalidParams, "unsupported label selector %q", selector)
		}
	}
	return true, nil
}

func labelsOf(content map[string]any) map[string]string {
	md, _ := content["metadata"].(map[string]any)
	raw, _ := md["labels"].(map[string]any)
	out := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// diff renders a minimal line diff of two objects as indented JSON
// ("-" removed, "+" added, " " context), Secret values masked unless
// reveal.
func diff(kind string, before, after map[string]any, reveal func(string) bool) string {
	render := func(m map[string]any) []string {
		if m == nil {
			return nil
		}
		raw, _ := json.Marshal(m)
		prepared, err := protocol.PrepareObject(raw, kind, reveal)
		if err != nil {
			prepared = raw
		}
		var v any
		_ = json.Unmarshal(prepared, &v)
		b, _ := json.MarshalIndent(v, "", "  ")
		return strings.Split(string(b), "\n")
	}
	a, b := render(before), render(after)
	// Longest common subsequence: objects in tests are small.
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out strings.Builder
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			out.WriteString(" " + a[i] + "\n")
			i++
			j++
		case j < len(b) && (i == len(a) || lcs[i][j+1] >= lcs[i+1][j]):
			out.WriteString("+" + b[j] + "\n")
			j++
		default:
			out.WriteString("-" + a[i] + "\n")
			i++
		}
	}
	return out.String()
}
