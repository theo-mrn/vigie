package logs

import (
	"strings"
	"testing"
)

func TestTokenizeJSON(t *testing.T) {
	line := `{"level":"error","status":502,"ok":false,"empty":null,"msg":"boom"}`
	toks, ok := TokenizeJSON(line)
	if !ok || len(toks) == 0 {
		t.Fatalf("expected valid JSON tokens, ok=%v len=%d", ok, len(toks))
	}
	var gotKey, gotErr, gotNum, gotBool, gotNull bool
	for _, tk := range toks {
		text := line[tk.Start:tk.End]
		switch {
		case tk.Kind == JSONKey && text == `"level"`:
			gotKey = true
		case tk.Kind == JSONLevelError && text == `"error"`:
			gotErr = true
		case tk.Kind == JSONNumber && text == "502":
			gotNum = true
		case tk.Kind == JSONBool && text == "false":
			gotBool = true
		case tk.Kind == JSONNull && text == "null":
			gotNull = true
		}
	}
	if !gotKey || !gotErr || !gotNum || !gotBool || !gotNull {
		t.Fatalf("missing expected tokens: key=%v err=%v num=%v bool=%v null=%v", gotKey, gotErr, gotNum, gotBool, gotNull)
	}
	if _, ok := TokenizeJSON("plain log line"); ok {
		t.Fatal("plain line must not tokenize as JSON")
	}
}

func TestCompileAndMatchFilter(t *testing.T) {
	// TestGoldenLogsFilter compatibility: invalid regex in level=(warn|error
	_, err := CompileFilter("level=(warn|error")
	if err == nil || !strings.Contains(err.Error(), "missing closing )") {
		t.Fatalf("expected missing closing ) error, got %v", err)
	}
	f, err := CompileFilter("level=(warn|error)")
	if err != nil {
		t.Fatal(err)
	}
	if !f.Match(`level=warn msg="slow"`) || !f.Match(`{"level":"error","msg":"fail"}`) || f.Match(`level=info msg="ok"`) {
		t.Fatal("level=(warn|error) match mismatch")
	}

	// Combined JSON/logfmt numeric + string filter.
	f2, err := CompileFilter("level=error status>=500")
	if err != nil {
		t.Fatal(err)
	}
	if !f2.Match(`{"level":"error","status":503}`) || f2.Match(`{"level":"error","status":404}`) || f2.Match(`{"level":"info","status":503}`) {
		t.Fatal("combined numeric filter mismatch")
	}
	if !f2.Match(`level=error status=502ms`) {
		t.Fatal("expected leading float parsing on logfmt 502ms")
	}

	// Classic regex compatibility.
	f3, err := CompileFilter(`\b5\d\d$`)
	if err != nil {
		t.Fatal(err)
	}
	if !f3.Match("POST /pay 500") || f3.Match("POST /pay 200") {
		t.Fatal("classic regex filter mismatch")
	}
	if _, err := CompileFilter("(unclosed"); err == nil {
		t.Fatal("expected invalid regex error")
	}
}
