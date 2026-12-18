package pages

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/parser"
	"github.com/evanw/esbuild/pkg/api"
	"github.com/go-sourcemap/sourcemap"
)

type compiledTemplate struct {
	file        string
	hash        string
	isMarkdown  bool
	program     *goja.Program
	lineMap     []int // 1-based generated input line -> 1-based template source line
	consumer    *sourcemap.Consumer
	remap       []int // cached runtime output line -> template line
	err         error
	frontMatter map[string]any
	static      bool
	staticOut   string
}

type compiledCode struct {
	file       string
	kind       string
	hash       string
	program    *goja.Program
	consumer   *sourcemap.Consumer
	lineOffset int
	err        error
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

const esTarget = api.ES2022 // goja in go.mod handles ES2022 (optional chaining, nullish, private fields, classes)

type asyncFinding struct {
	idx file.Idx
	msg string
}

// findAsyncInProgram walks the goja parser AST (esbuild output) for async
// functions/arrows/methods/async generators, await expressions and for-await.
func findAsyncInProgram(prog *ast.Program, fset *file.FileSet) (int, int, string, bool) {
	if prog == nil || fset == nil {
		return 0, 0, "", false
	}
	var best asyncFinding
	found := false
	visited := map[uintptr]bool{}
	var visit func(v reflect.Value)
	record := func(idx file.Idx, msg string) {
		if !found || idx < best.idx {
			best = asyncFinding{idx: idx, msg: msg}
			found = true
		}
	}
	visit = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				visit(v.Elem())
			}
		case reflect.Ptr:
			if v.IsNil() {
				return
			}
			ptr := v.Pointer()
			if visited[ptr] {
				return
			}
			visited[ptr] = true
			if v.CanInterface() {
				switch n := v.Interface().(type) {
				case *ast.AwaitExpression:
					record(n.Await, "pages are synchronous on this platform: `await` is not supported")
				case *ast.FunctionLiteral:
					if n.Async {
						idx := n.Function
						if idx <= 0 {
							idx = n.Idx0()
						}
						record(idx, "pages are synchronous on this platform: `async` functions are not supported")
					}
				case *ast.ArrowFunctionLiteral:
					if n.Async {
						record(n.Start, "pages are synchronous on this platform: `async` functions are not supported")
					}
				case *ast.ForOfStatement:
					if n.Await {
						record(n.For, "pages are synchronous on this platform: `for await` is not supported")
					}
				}
			}
			visit(v.Elem())
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				f := v.Field(i)
				if f.CanInterface() {
					visit(f)
				}
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				visit(v.Index(i))
			}
		}
	}
	visit(reflect.ValueOf(prog.Body))
	if !found {
		return 0, 0, "", false
	}
	pos := fset.Position(best.idx)
	return pos.Line, pos.Column, best.msg, true
}

func mapCompiledLine(consumer *sourcemap.Consumer, line, col int, lineMap []int) int {
	in := line
	if consumer != nil && line > 0 {
		c := col - 1
		if c < 0 {
			c = 0
		}
		if _, _, l, _, ok := consumer.Source(line, c); ok {
			in = l
		}
	}
	if lineMap != nil {
		return mapInputLine(lineMap, in)
	}
	if in < 1 {
		in = 1
	}
	return in
}

// checkAsyncProgram parses the esbuild output with goja's parser and reports
// the first async/await construct with its source-mapped line.
func checkAsyncProgram(rel, output string, consumer *sourcemap.Consumer, lineMap []int) (int, error) {
	var fset file.FileSet
	prog, err := parser.ParseFile(&fset, rel, output, 0)
	if err != nil {
		// A syntax error will be reported by goja.Compile below.
		return 0, nil
	}
	line, col, msg, found := findAsyncInProgram(prog, &fset)
	if !found {
		return 0, nil
	}
	line = mapCompiledLine(consumer, line, col, lineMap)
	return line, fmt.Errorf("%s: line %d: %s", rel, line, msg)
}

func isAsyncTransformError(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "await") || strings.Contains(t, "async")
}

func (p *Pages) compileTemplate(rel, src string, stripTS, isMarkdown bool) (*compiledTemplate, error) {
	tmpl := &compiledTemplate{file: rel, hash: sha256Hex([]byte(src)), isMarkdown: isMarkdown}
	if isMarkdown {
		body, fm, err := splitFrontMatter(src)
		if err != nil {
			tmpl.err = fmt.Errorf("%s: line 1: front matter: %v", rel, err)
			return tmpl, tmpl.err
		}
		if len(fm) > 0 {
			normalized := make(map[string]any, len(fm))
			for k, v := range fm {
				normalized[k] = normalizeYAMLValue(v)
			}
			tmpl.frontMatter = normalized
		}
		src = body
	}

	parts, err := parseTemplate(src)
	if err != nil {
		tmpl.err = fmt.Errorf("%s: %v", rel, err)
		return tmpl, tmpl.err
	}
	static := true
	var staticOut strings.Builder
	for _, part := range parts {
		if part.kind == partLiteral {
			staticOut.WriteString(part.text)
			continue
		}
		if part.kind == partComment {
			continue
		}
		static = false
		break
	}
	if static {
		tmpl.static = true
		tmpl.staticOut = staticOut.String()
	}
	gen, lineMap := generateTemplate(parts)
	tmpl.lineMap = lineMap
	loader := api.LoaderJS
	label := "JavaScript"
	if stripTS {
		loader = api.LoaderTS
		label = "TypeScript"
	}
	res := api.Transform(gen, api.TransformOptions{
		Loader:     loader,
		Target:     esTarget,
		Sourcemap:  api.SourceMapExternal,
		Sourcefile: rel,
		LogLevel:   api.LogLevelSilent,
	})
	if len(res.Errors) > 0 {
		e := res.Errors[0]
		srcLine := 1
		if e.Location != nil && e.Location.Line > 0 {
			srcLine = mapInputLine(lineMap, e.Location.Line)
		}
		if isAsyncTransformError(e.Text) {
			tmpl.err = fmt.Errorf("%s: line %d: pages are synchronous on this platform: %s: %s", rel, srcLine, label, e.Text)
		} else {
			tmpl.err = fmt.Errorf("%s: line %d: %s: %s", rel, srcLine, label, e.Text)
		}
		return tmpl, tmpl.err
	}
	if len(res.Map) > 0 {
		if c, perr := sourcemap.Parse(rel, res.Map); perr == nil {
			tmpl.consumer = c
		}
	}
	if _, aerr := checkAsyncProgram(rel, string(res.Code), tmpl.consumer, lineMap); aerr != nil {
		tmpl.err = aerr
		return tmpl, tmpl.err
	}
	prog, cerr := goja.Compile(rel, string(res.Code), false)
	if cerr != nil {
		srcLine := 1
		if ex, ok := cerr.(*goja.Exception); ok {
			for _, f := range ex.Stack() {
				if f.Position().Line > 0 {
					srcLine = mapRuntimeTemplateLine(tmpl, f.Position().Line)
					break
				}
			}
		} else if mesg := cerr.Error(); mesg != "" {
			// "Line N" fallback
			var ln int
			if _, serr := fmt.Sscanf(mesg, "SyntaxError: %s", new(string)); serr == nil {
				_ = ln
			}
		}
		tmpl.err = fmt.Errorf("%s: line %d: %s: %s", rel, srcLine, label, cerr.Error())
		return tmpl, tmpl.err
	}
	tmpl.program = prog
	p.compileCount.Add(1)
	return tmpl, nil
}

func mapInputLine(lineMap []int, line int) int {
	if line >= 1 && line <= len(lineMap) {
		if m := lineMap[line-1]; m > 0 {
			return m
		}
		// search forward/backward for nearest mapped line
		for i := line - 1; i < len(lineMap); i++ {
			if lineMap[i] > 0 {
				return lineMap[i]
			}
		}
		for i := line - 2; i >= 0; i-- {
			if lineMap[i] > 0 {
				return lineMap[i]
			}
		}
	}
	return 1
}

func mapRuntimeTemplateLine(tmpl *compiledTemplate, outLine int) int {
	inLine := outLine
	if tmpl.consumer != nil {
		if _, _, l, _, ok := tmpl.consumer.Source(outLine, 0); ok {
			inLine = l
		}
	}
	return mapInputLine(tmpl.lineMap, inLine)
}

func (p *Pages) compileCode(rel, src string, stripTS, checkAsync bool) (*compiledCode, error) {
	code := &compiledCode{file: rel, hash: sha256Hex([]byte(src))}
	loader := api.LoaderJS
	label := "JavaScript"
	if stripTS {
		loader = api.LoaderTS
		label = "TypeScript"
	}
	res := api.Transform(src, api.TransformOptions{
		Loader:     loader,
		Target:     esTarget,
		Format:     api.FormatCommonJS,
		Sourcemap:  api.SourceMapExternal,
		Sourcefile: rel,
		LogLevel:   api.LogLevelSilent,
	})
	if len(res.Errors) > 0 {
		e := res.Errors[0]
		line := 1
		if e.Location != nil && e.Location.Line > 0 {
			line = e.Location.Line
		}
		if isAsyncTransformError(e.Text) {
			code.err = fmt.Errorf("%s: line %d: pages are synchronous on this platform: %s: %s", rel, line, label, e.Text)
		} else {
			code.err = fmt.Errorf("%s: line %d: %s: %s", rel, line, label, e.Text)
		}
		return code, code.err
	}
	if len(res.Map) > 0 {
		if c, perr := sourcemap.Parse(rel, res.Map); perr == nil {
			code.consumer = c
		}
	}
	if checkAsync {
		if _, aerr := checkAsyncProgram(rel, string(res.Code), code.consumer, nil); aerr != nil {
			code.err = aerr
			return code, code.err
		}
	}
	wrapped := "(function(exports, module, require, __filename, __dirname) {\n" + string(res.Code) + "\n})"
	code.lineOffset = 1
	prog, cerr := goja.Compile(rel, wrapped, false)
	if cerr != nil {
		code.err = fmt.Errorf("%s: line 1: %s: %s", rel, label, cerr.Error())
		return code, code.err
	}
	code.program = prog
	p.compileCount.Add(1)
	return code, nil
}

func mapRuntimeCodeLine(c *compiledCode, outLine int) int {
	if outLine <= 0 {
		return 1
	}
	line := outLine - c.lineOffset
	if line < 1 {
		line = 1
	}
	if c.consumer != nil {
		if _, _, l, _, ok := c.consumer.Source(line, 0); ok {
			return l
		}
	}
	return line
}
