// Package bundle builds secret-free incident diagnostic bundles (Markdown
// or .tar.gz) combining redacted YAML, problems, security findings, events,
// and bounded current/previous container logs.
package bundle

import (
	"regexp"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/audit"
)

// Redacted is the marker written in place of scrubbed secrets.
const Redacted = "[REDACTED]"

var (
	rePEMBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reAuthHdr  = regexp.MustCompile(`(?i)\b(Authorization["']?\s*[:=]\s*["']?(?:Bearer|Basic)\s+)[^\s"',;]+`)
	reBearer   = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/-]{12,}=*`)
	reURLCreds = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+):([^/\s@]+)@`)
	reJWT      = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	reAWSKey   = regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)
	reGHToken  = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`)
	reSlack    = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)
	reSK       = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`)
	reKV       = regexp.MustCompile(`(?i)(["']?)([A-Za-z_][A-Za-z0-9_.-]*)(["']?\s*[:=]\s*)(["']?)([^\s"',;}\]]+)(["']?)`)
	reFlag     = regexp.MustCompile(`(?i)(--?(?:password|passwd|secret|token|api[-_]?key|private[-_]?key|passphrase|credential)[= ]+)(\S+)`)
)

// RedactText scrubs common credential patterns and secret-named key/value
// pairs from arbitrary text (logs, events, annotations, YAML).
func RedactText(s string) string {
	if s == "" {
		return s
	}
	s = rePEMBlock.ReplaceAllString(s, Redacted+"-PRIVATE-KEY")
	s = reAuthHdr.ReplaceAllString(s, "${1}"+Redacted)
	s = reBearer.ReplaceAllString(s, "${1}"+Redacted)
	s = reURLCreds.ReplaceAllString(s, "${1}${2}:"+Redacted+"@")
	s = reJWT.ReplaceAllString(s, Redacted+"-JWT")
	s = reAWSKey.ReplaceAllString(s, Redacted+"-AWS-KEY")
	s = reGHToken.ReplaceAllString(s, Redacted+"-GH-TOKEN")
	s = reSlack.ReplaceAllString(s, Redacted+"-SLACK-TOKEN")
	s = reSK.ReplaceAllString(s, Redacted+"-API-KEY")
	s = reFlag.ReplaceAllString(s, "${1}"+Redacted)
	s = reKV.ReplaceAllStringFunc(s, func(m string) string {
		parts := reKV.FindStringSubmatch(m)
		if len(parts) != 7 {
			return m
		}
		key, val := parts[2], parts[5]
		if !isSecretKVKey(key) || val == "" || val == Redacted || strings.HasPrefix(val, Redacted) {
			return m
		}
		if strings.HasPrefix(val, "••••") {
			return m
		}
		return parts[1] + parts[2] + parts[3] + parts[4] + Redacted + parts[6]
	})
	return s
}

func isSecretKVKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	// Avoid clobbering harmless metadata fields like "data:" or "key:" in YAML prose
	// unless they specifically look like secret names.
	switch lk {
	case "value", "data", "stringdata", "key", "content", "env":
		return false
	}
	return audit.IsSecretParam(k)
}

func isSensitiveName(k string) bool {
	return audit.IsSecretParam(k)
}
