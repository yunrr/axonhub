// 职责: 验证显式模板语义、AST 迁移等价性、例外和只读审计命令。
// 关联文件:
//
//	internal/server/orchestrator/template_audit.go
//	internal/server/orchestrator/override.go
package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"
)

func TestOverrideTemplateExplicitFunctionContracts(t *testing.T) {
	input := RenderContext{Model: "CLAUDE-sonnet"}
	for _, tc := range []struct{ source, want string }{
		{`{{contains "CLAUDE" .Model}}`, "true"},
		{`{{.Model | contains "CLAUDE"}}`, "true"},
		{`{{contains .Model "CLAUDE"}}`, "false"},
		{`{{containsValue .Model "CLAUDE"}}`, "true"},
		{`{{containsValue "CLAUDE" .Model}}`, "false"},
		{`{{.Model | lower | contains "claude"}}`, "true"},
		{`{{match .Model "^CLAUDE-"}}`, "true"},
		{`{{.Model | regexMatch "^CLAUDE-"}}`, "true"},
		{`{{.Model | globMatch "CLAUDE-*"}}`, "true"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			require.Equal(t, tc.want, renderTemplate(context.Background(), tc.source, input))
		})
	}
}

func TestTemplateAuditLegacyMigrationEquivalent(t *testing.T) {
	inputs := []RenderContext{
		{Model: "CLAUDE-sonnet", Metadata: map[string]string{"needle": "claude", "literal": "contains"}},
		{Model: "gpt-4", Metadata: map[string]string{"needle": "claude", "literal": "other"}},
		{Model: "", Metadata: map[string]string{"needle": "", "literal": "contains"}},
	}
	for _, tc := range []struct {
		name, source, want string
		calls              int
	}{
		{"literal", `{{contains "abc" "b"}}`, `{{containsValue "abc" "b"}}`, 1},
		{"value-first", `{{contains .Model "CLAUDE"}}`, `{{containsValue .Model "CLAUDE"}}`, 1},
		{"pipeline", `{{"CLAUDE" | contains .Model}}`, `{{"CLAUDE" | containsValue .Model}}`, 1},
		{"nested-lower", `{{contains (lower .Model) "claude"}}`, `{{containsValue (lower .Model) "claude"}}`, 1},
		{"dynamic", `{{contains (lower .Model) (index .Metadata "needle")}}`, `{{containsValue (lower .Model) (index .Metadata "needle")}}`, 1},
		// A template comment occupies its own action. The following action keeps
		// Unicode and comment bytes before the identifier whose AST offset is edited.
		{"unicode-trim-and-comment", "前缀 {{- /* contains is text */ -}}{{- contains .Model `CLAUDE` -}} 后缀", "前缀 {{- /* contains is text */ -}}{{- containsValue .Model `CLAUDE` -}} 后缀", 1},
		{"literal-identifier", `{{contains (index .Metadata "literal") "contains"}}`, `{{containsValue (index .Metadata "literal") "contains"}}`, 1},
		{"branches", `{{if contains .Model "CLAUDE"}}{{contains .Model "sonnet"}}{{else}}no{{end}}`, `{{if containsValue .Model "CLAUDE"}}{{containsValue .Model "sonnet"}}{{else}}no{{end}}`, 2},
		{"named", `{{define "check"}}{{contains .Model "CLAUDE"}}{{end}}{{template "check" .}}`, `{{define "check"}}{{containsValue .Model "CLAUDE"}}{{end}}{{template "check" .}}`, 1},
		{"variable", `{{$x := lower .Model}}{{contains $x "claude"}}`, `{{$x := lower .Model}}{{containsValue $x "claude"}}`, 1},
		{"range-with", `{{with .Metadata}}{{range $k, $v := .}}{{contains $v "claude"}}{{end}}{{end}}`, `{{with .Metadata}}{{range $k, $v := .}}{{containsValue $v "claude"}}{{end}}{{end}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := template.New("fixture").Funcs(overrideTemplateFuncs).Parse(tc.source)
			require.NoError(t, err, "migration fixture must be valid Go template syntax before auditing")
			result := AuditOverrideTemplate(TemplateAuditEntry{Template: tc.source, Syntax: TemplateSyntaxLegacy, Inputs: inputs}, true)
			require.Empty(t, result.Exceptions)
			require.Equal(t, "migration-preview", result.Status)
			require.Equal(t, tc.calls, result.ContainsCalls)
			require.Equal(t, len(inputs), result.CheckedInputs)
			require.NotNil(t, result.Preview)
			require.Equal(t, tc.want, *result.Preview)
			// The preview is itself a readable new template, and re-auditing is
			// idempotent without any remaining same-name order ambiguity.
			again := AuditOverrideTemplate(TemplateAuditEntry{Template: *result.Preview, Inputs: inputs}, true)
			require.Equal(t, "unchanged", again.Status)
			require.Equal(t, 0, again.ContainsCalls)
			require.Equal(t, tc.want, *again.Preview)
		})
	}
}

func TestTemplateAuditExceptionsAndUpstream(t *testing.T) {
	for _, tc := range []struct{ source, syntax, exception string }{
		{`{{contains "abc" "b"}}`, "", "contains-order-requires-explicit-syntax"},
		{`{{contains .Model "claude"}}`, "", "contains-order-requires-explicit-syntax"},
		{`{{.Model | contains "claude"}}`, "", "contains-order-requires-explicit-syntax"},
		{`{{contains (lower .Model) (index .Metadata "needle")}}`, "", "contains-order-requires-explicit-syntax"},
		{`{{call .Metadata.fn .Model}}`, TemplateSyntaxLegacy, "indirect-function-call"},
		{`{{call contains .Model "x"}}`, TemplateSyntaxLegacy, "contains-function-value"},
		{`{{contains`, TemplateSyntaxLegacy, "template-parse-error"},
		{"前缀 {{- /* contains is text */ contains .Model `CLAUDE` -}} 后缀", TemplateSyntaxLegacy, "template-parse-error"},
		{`{{contains "x"}}`, TemplateSyntaxLegacy, "contains-arity"},
		{`{{contains .Metadata "x"}}`, TemplateSyntaxLegacy, "source-render-error"},
		{`{{contains "x" "y"}}`, "guess", "unknown-syntax"},
	} {
		t.Run(tc.exception+tc.source, func(t *testing.T) {
			result := AuditOverrideTemplate(TemplateAuditEntry{Template: tc.source, Syntax: tc.syntax, Inputs: []RenderContext{{Model: "m1"}}}, true)
			require.Equal(t, "exception", result.Status)
			require.Contains(t, result.Exceptions, tc.exception)
			require.Nil(t, result.Preview, "never emit a partial migration")
		})
	}
	source := `{{.Model | lower | contains "claude"}}`
	result := AuditOverrideTemplate(TemplateAuditEntry{Template: source, Syntax: TemplateSyntaxUpstream, Inputs: []RenderContext{{Model: "CLAUDE-sonnet"}}}, true)
	require.Equal(t, "unchanged", result.Status)
	require.Equal(t, 1, result.CheckedInputs)
	require.Equal(t, source, *result.Preview)
	plain := AuditOverrideTemplate(TemplateAuditEntry{Template: `literal contains {{"contains"}}`}, true)
	require.Equal(t, 0, plain.ContainsCalls)
	require.Equal(t, "unchanged", plain.Status)
}

func TestTemplateAuditCommandReadOnlyAndRedacted(t *testing.T) {
	t.Chdir(t.TempDir())
	source := []TemplateAuditEntry{{Template: `{{contains .Model "private-needle"}}`, Syntax: TemplateSyntaxLegacy, Inputs: []RenderContext{{Model: "private-needle-model"}}}}
	data, err := json.Marshal(source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("inventory.json", data, 0o600))
	before, err := os.ReadFile("inventory.json")
	require.NoError(t, err)
	var output bytes.Buffer
	require.NoError(t, RunTemplateAuditCommand([]string{"--input", "inventory.json"}, &output))
	require.NotContains(t, output.String(), "private-needle")
	require.NotContains(t, output.String(), "containsValue")
	require.Contains(t, output.String(), `"checked_inputs": 1`)
	after, err := os.ReadFile("inventory.json")
	require.NoError(t, err)
	require.Equal(t, before, after)
	files, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Len(t, files, 1)
	output.Reset()
	require.NoError(t, RunTemplateAuditCommand([]string{"--input", "inventory.json", "--preview"}, &output))
	require.Contains(t, output.String(), "containsValue")
	require.Contains(t, output.String(), "private-needle")
}

func TestTemplateAuditCommandRejectsUnsafeOrInvalidInput(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{nil, {"--input", "../inventory.json"}, {"--input", filepath.Join(string(filepath.Separator), "inventory.json")}, {"--input", "missing.json"}, {"--input", "x", "extra"}} {
		require.Error(t, RunTemplateAuditCommand(args, &bytes.Buffer{}))
	}
	for _, source := range []string{`not-json`, `[] {}`, `[{"template":"x","unexpected":"private"}]`} {
		require.NoError(t, os.WriteFile("inventory.json", []byte(source), 0o600))
		var output bytes.Buffer
		err := RunTemplateAuditCommand([]string{"--input", "inventory.json"}, &output)
		require.Error(t, err)
		require.Empty(t, output.String())
		require.NotContains(t, err.Error(), source)
	}
	require.NoError(t, os.WriteFile("inventory.json", []byte(`[{"template":"{{contains \"private-value\" \"x\"}}"}]`), 0o600))
	var output bytes.Buffer
	err := RunTemplateAuditCommand([]string{"--input", "inventory.json", "--preview"}, &output)
	require.ErrorContains(t, err, "1 unresolved exceptions")
	require.Contains(t, output.String(), "contains-order-requires-explicit-syntax")
	require.False(t, strings.Contains(output.String(), "private-value"))
}
