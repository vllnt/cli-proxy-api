package usagestats

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImportRejectsFractionalUntil(t *testing.T) {
	now := mustTime(t, "2026-12-01T12:00:00Z")
	path := writeLines(t, importLineJSON("2026-12-01T08:00:00Z", "team-a", "model-a", 1, 1))
	until := mustTime(t, "2026-12-01T11:00:00Z").Add(500 * time.Millisecond)
	if _, err := Import(NewStore(t.TempDir()+"/s.db"), path, until, now, defaultRetention()); err == nil {
		t.Fatal("a fractional until must be rejected")
	}
}

func TestImportLineTypesAndSummaryJSON(t *testing.T) {
	for _, line := range []string{
		`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","input_tokens":"5"}`,
		`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","input_tokens":1.5}`,
		`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","failed":"yes"}`,
		`{"ts":"2026-12-01T10:00:00Z","key_id":7}`,
		`["2026-12-01T10:00:00Z"]`,
		`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a"`,
	} {
		if _, ok := eventFromLine([]byte(line)); ok {
			t.Errorf("line %s must be invalid", line)
		}
	}
	ev, ok := eventFromLine([]byte(`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","model":null,"failed":true,"input_tokens":5}`))
	if !ok || !ev.Failed || ev.Model != "" || ev.Detail.InputTokens != 5 {
		t.Fatalf("event = %+v ok=%v", ev, ok)
	}
	out, err := ImportSummary{Read: 4, Imported: 2, SkippedAfterUntil: 1, Invalid: 1, From: "F", Until: "T"}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"read":4,"imported":2,"skipped_after_until":1,"invalid":1,"from":"F","until":"T"}`; string(out) != want {
		t.Fatalf("summary JSON = %s, want %s", out, want)
	}
}

// AGENTS.md: JSON goes through ojson, Base64 through moego base64.
func TestPackageUsesRequiredJSONAndBase64Libraries(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := map[string]bool{"encoding/json": true, "encoding/base64": true, "github.com/tidwall/gjson": true, "github.com/tidwall/sjson": true}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, errParse := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if errParse != nil {
			t.Fatal(errParse)
		}
		for _, imp := range f.Imports {
			if path := strings.Trim(imp.Path.Value, `"`); banned[path] {
				t.Errorf("%s imports %s; use github.com/MoeForge/moego/ojson or moego/base64", name, path)
			}
		}
	}
}

func TestImportRejectsFractionalAndOverflowingTokenCounts(t *testing.T) {
	for _, n := range []string{"1.0000000000000001", "9007199254740992.1", "1.5", "1e3", "9223372036854775808"} {
		line := `{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","input_tokens":` + n + `}`
		if _, ok := eventFromLine([]byte(line)); ok {
			t.Errorf("input_tokens %s must make the line invalid", n)
		}
	}
	ev, ok := eventFromLine([]byte(`{"ts":"2026-12-01T10:00:00Z","key_id":"team-a","input_tokens":9007199254740993}`))
	if !ok || ev.Detail.InputTokens != 9007199254740993 {
		t.Fatalf("a large exact integer must be kept: %+v ok=%v", ev.Detail, ok)
	}
}
