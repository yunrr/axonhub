// 职责: 对显式提供的本地模板清单做只读 AST 审计和旧 contains 迁移预览。
// 关联文件:
//
//	internal/server/orchestrator/override.go
//	cmd/axonhub/main.go
//
// 注意事项:
//
//	参数方向只由 syntax 声明决定；默认输出不含模板正文，不访问配置搜索路径或数据库。
package orchestrator

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
)

const (
	TemplateSyntaxLegacy   = "legacy-value-first"
	TemplateSyntaxUpstream = "upstream"
)

// TemplateAuditEntry is an explicit local export, not a database/config loader.
// Syntax records the operator's provenance decision, never an inferred order.
type TemplateAuditEntry struct {
	Template string          `json:"template"`
	Syntax   string          `json:"syntax,omitempty"`
	Inputs   []RenderContext `json:"inputs,omitempty"`
}

type TemplateAuditResult struct {
	Index         int      `json:"index"`
	Status        string   `json:"status"`
	ContainsCalls int      `json:"contains_calls"`
	CallForms     []string `json:"call_forms,omitempty"`
	CheckedInputs int      `json:"checked_inputs"`
	Exceptions    []string `json:"exceptions,omitempty"`
	Preview       *string  `json:"preview,omitempty"`
}

type templateContainsAudit struct {
	positions  []int
	forms      []string
	exceptions []string
}

// walk visits actual template syntax, including pipelines, nested commands,
// branches and named templates. Text and quoted strings are never rewritten.
func (a *templateContainsAudit) walk(node parse.Node) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				a.walk(child)
			}
		}
	case *parse.ActionNode:
		a.walk(n.Pipe)
	case *parse.PipeNode:
		if n != nil {
			for i, cmd := range n.Cmds {
				if len(cmd.Args) > 0 {
					if id, ok := cmd.Args[0].(*parse.IdentifierNode); ok && id.Ident == "contains" {
						form := "direct"
						arguments := len(cmd.Args) - 1
						if i > 0 {
							form = "pipeline"
							arguments++
						}
						if arguments != 2 {
							a.exceptions = append(a.exceptions, "contains-arity")
						}
						a.forms = append(a.forms, form)
					}
				}
				a.walk(cmd)
			}
		}
	case *parse.CommandNode:
		for i, arg := range n.Args {
			if id, ok := arg.(*parse.IdentifierNode); ok {
				switch id.Ident {
				case "contains":
					if i == 0 {
						a.positions = append(a.positions, int(id.Pos))
					} else {
						a.exceptions = append(a.exceptions, "contains-function-value")
					}
				case "call":
					// A runtime function value has no statically provable argument contract.
					a.exceptions = append(a.exceptions, "indirect-function-call")
				}
			} else {
				a.walk(arg)
			}
		}
	case *parse.IfNode:
		a.walk(n.Pipe)
		a.walk(n.List)
		a.walk(n.ElseList)
	case *parse.RangeNode:
		a.walk(n.Pipe)
		a.walk(n.List)
		a.walk(n.ElseList)
	case *parse.WithNode:
		a.walk(n.Pipe)
		a.walk(n.List)
		a.walk(n.ElseList)
	case *parse.TemplateNode:
		a.walk(n.Pipe)
	case *parse.ChainNode:
		a.walk(n.Node)
	}
}

// AuditOverrideTemplate returns a reviewable proposal only. Unknown provenance
// and indirect calls are explicit exceptions; they are never silently migrated.
func AuditOverrideTemplate(entry TemplateAuditEntry, preview bool) TemplateAuditResult {
	result := TemplateAuditResult{Status: "unchanged"}
	if entry.Syntax != "" && entry.Syntax != TemplateSyntaxLegacy && entry.Syntax != TemplateSyntaxUpstream {
		result.Status = "exception"
		result.Exceptions = []string{"unknown-syntax"}
		return result
	}
	tmpl, err := template.New("override").Funcs(overrideTemplateFuncs).Parse(entry.Template)
	if err != nil {
		result.Status = "exception"
		result.Exceptions = []string{"template-parse-error"}
		return result
	}
	var audit templateContainsAudit
	for _, named := range tmpl.Templates() {
		audit.walk(named.Tree.Root)
	}
	slices.Sort(audit.positions)
	audit.positions = slices.Compact(audit.positions)
	result.ContainsCalls = len(audit.positions)
	slices.Sort(audit.forms)
	result.CallForms = slices.Compact(audit.forms)
	if entry.Syntax != TemplateSyntaxUpstream {
		result.Exceptions = audit.exceptions
		if result.ContainsCalls > 0 && entry.Syntax == "" {
			result.Exceptions = append(result.Exceptions, "contains-order-requires-explicit-syntax")
		}
	}
	if len(result.Exceptions) > 0 {
		slices.Sort(result.Exceptions)
		result.Exceptions = slices.Compact(result.Exceptions)
		result.Status = "exception"
		return result
	}
	proposal := entry.Template
	if entry.Syntax == TemplateSyntaxLegacy && result.ContainsCalls > 0 {
		// Positions refer to bytes in the original source; descending edits keep
		// whitespace, comments, literals, trim markers and JSON framing intact.
		for i := len(audit.positions) - 1; i >= 0; i-- {
			pos := audit.positions[i]
			if pos < 0 || pos+len("contains") > len(proposal) || proposal[pos:pos+len("contains")] != "contains" {
				result.Status = "exception"
				result.Exceptions = []string{"unsupported-parser-position"}
				return result
			}
			proposal = proposal[:pos] + "containsValue" + proposal[pos+len("contains"):]
		}
		result.Status = "migration-preview"
	}
	// Compare with the declared source semantics using the same real engine and
	// inputs. Rendering errors or differing results block the entire proposal.
	beforeFuncs := template.FuncMap{}
	for name, fn := range overrideTemplateFuncs {
		beforeFuncs[name] = fn
	}
	if entry.Syntax == TemplateSyntaxLegacy {
		beforeFuncs["contains"] = strings.Contains
	}
	before, beforeErr := template.New("override").Funcs(beforeFuncs).Parse(entry.Template)
	after, afterErr := template.New("override").Funcs(overrideTemplateFuncs).Parse(proposal)
	if beforeErr != nil || afterErr != nil {
		result.Status = "exception"
		result.Exceptions = []string{"migration-parse-error"}
		return result
	}
	for _, input := range entry.Inputs {
		var oldOutput, newOutput bytes.Buffer
		if err := before.Execute(&oldOutput, input); err != nil {
			result.Status = "exception"
			result.Exceptions = []string{"source-render-error"}
			return result
		}
		if err := after.Execute(&newOutput, input); err != nil {
			result.Status = "exception"
			result.Exceptions = []string{"preview-render-error"}
			return result
		}
		if oldOutput.String() != newOutput.String() {
			result.Status = "exception"
			result.Exceptions = []string{"render-result-mismatch"}
			return result
		}
		result.CheckedInputs++
	}
	if preview {
		result.Preview = &proposal
	}
	return result
}

// RunTemplateAuditCommand never loads conf.Module, opens a database or writes a
// file. Only --preview includes source text, intended for private local review.
// The explicit input must resolve inside the current workspace (including links).
func RunTemplateAuditCommand(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("template-audit", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	input := flags.String("input", "", "workspace-relative JSON template inventory")
	preview := flags.Bool("preview", false, "include proposed templates in stdout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *input == "" {
		return errors.New("usage: axonhub template-audit --input <workspace-relative.json> [--preview]")
	}
	clean := filepath.Clean(*input)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return errors.New("template audit input must be inside the current workspace")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return errors.New("cannot resolve template audit workspace")
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return errors.New("cannot resolve template audit workspace")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, clean))
	if err != nil {
		return errors.New("cannot resolve template audit input")
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("template audit input must resolve inside the current workspace")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return errors.New("cannot open template audit input")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var entries []TemplateAuditEntry
	if err := decoder.Decode(&entries); err != nil {
		return errors.New("invalid template audit inventory JSON")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after template audit inventory")
	}
	results := make([]TemplateAuditResult, len(entries))
	exceptions := 0
	migrations := 0
	for i, entry := range entries {
		results[i] = AuditOverrideTemplate(entry, *preview)
		results[i].Index = i
		if results[i].Status == "exception" {
			exceptions++
		}
		if results[i].Status == "migration-preview" {
			migrations++
		}
	}
	report := struct {
		Entries    []TemplateAuditResult `json:"entries"`
		Total      int                   `json:"total"`
		Migrations int                   `json:"migrations"`
		Exceptions int                   `json:"exceptions"`
	}{results, len(entries), migrations, exceptions}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return errors.New("cannot write template audit report")
	}
	if exceptions > 0 {
		return fmt.Errorf("template audit has %d unresolved exceptions", exceptions)
	}
	return nil
}
