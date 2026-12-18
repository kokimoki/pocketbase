package pages

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/dop251/goja"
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

var compileCount atomic.Int64

// scanAsync checks a JS/TS snippet for async functions / await. It is a small
// lexer that skips strings, comments, templates and regex-like literals so a
// word in a string does not trigger the refusal.
func scanAsync(src string, baseLine int) (int, error) {
	i := 0
	line := baseLine
	prev := ""
	n := len(src)

	isIdentStart := func(c byte) bool {
		return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	isIdentPart := func(c byte) bool {
		return isIdentStart(c) || (c >= '0' && c <= '9')
	}

	for i < n {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		// comments
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		// strings
		if c == '\'' || c == '"' {
			q := c
			i++
			for i < n {
				if src[i] == '\\' {
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
			prev = "str"
			continue
		}
		// template literals (including ${} expressions approximately)
		if c == '`' {
			i++
			depth := 0
			for i < n {
				if src[i] == '\\' {
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				if depth == 0 && src[i] == '`' {
					i++
					break
				}
				if src[i] == '$' && i+1 < n && src[i+1] == '{' {
					depth++
					i += 2
					continue
				}
				if depth > 0 && src[i] == '}' {
					depth--
				}
				i++
			}
			prev = "str"
			continue
		}
		// regex literal heuristic
		if c == '/' && i+1 < n && src[i+1] != '/' && src[i+1] != '*' &&
			(prev == "" || strings.Contains("(,=:[!&|?{};+-*%<>~^", string(prev)) || prev == "return" || prev == "case" || prev == "=>") {
			i++
			inClass := false
			for i < n {
				if src[i] == '\\' {
					i += 2
					continue
				}
				if src[i] == '[' {
					inClass = true
				} else if src[i] == ']' {
					inClass = false
				} else if src[i] == '/' && !inClass {
					i++
					for i < n && isIdentPart(src[i]) {
						i++
					}
					break
				} else if src[i] == '\n' {
					break
				}
				i++
			}
			prev = "re"
			continue
		}
		if isIdentStart(c) {
			start := i
			for i < n && isIdentPart(src[i]) {
				i++
			}
			word := src[start:i]
			if word == "await" && prev != "." {
				return line, fmt.Errorf("pages are synchronous on this platform: `await` is not supported")
			}
			if word == "async" && prev != "." {
				// find next non-space character
				j := i
				for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
					j++
				}
				next := byte(0)
				if j < n {
					next = src[j]
				}
				// allow object property `async: ...` and property access (handled above)
				if next != ':' && next != ',' && next != '}' {
					return line, fmt.Errorf("pages are synchronous on this platform: `async` functions are not supported")
				}
			}
			prev = word
			continue
		}
		// multi-char arrow for regex heuristic
		if c == '=' && i+1 < n && src[i+1] == '>' {
			prev = "=>"
			i += 2
			continue
		}
		prev = string(c)
		i++
	}
	return line, nil
}

func (p *Pages) compileTemplate(rel, src string, stripTS, isMarkdown bool) (*compiledTemplate, error) {
	tmpl := &compiledTemplate{file: rel, hash: sha256Hex([]byte(src)), isMarkdown: isMarkdown}
	if isMarkdown {
		body, fm, err := splitFrontMatter(src)
		if err != nil {
			tmpl.err = fmt.Errorf("%s: line 1: front matter: %v", rel, err)
			return tmpl, tmpl.err
		}
		tmpl.frontMatter = fm
		src = body
	}

	parts, err := parseTemplate(src)
	if err != nil {
		tmpl.err = fmt.Errorf("%s: %v", rel, err)
		return tmpl, tmpl.err
	}
	for _, part := range parts {
		if part.kind == partLiteral || part.kind == partComment {
			continue
		}
		if errLine, err := scanAsync(part.text, part.line); err != nil {
			tmpl.err = fmt.Errorf("%s: line %d: %v", rel, errLine, err)
			return tmpl, tmpl.err
		}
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
		tmpl.err = fmt.Errorf("%s: line %d: %s: %s", rel, srcLine, label, e.Text)
		return tmpl, tmpl.err
	}
	if len(res.Map) > 0 {
		if c, perr := sourcemap.Parse(rel, res.Map); perr == nil {
			tmpl.consumer = c
		}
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
	compileCount.Add(1)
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

func (p *Pages) compileCode(rel, src string, stripTS bool) (*compiledCode, error) {
	code := &compiledCode{file: rel, hash: sha256Hex([]byte(src))}
	if errLine, err := scanAsync(src, 1); err != nil {
		code.err = fmt.Errorf("%s: line %d: %v", rel, errLine, err)
		return code, code.err
	}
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
		code.err = fmt.Errorf("%s: line %d: %s: %s", rel, line, label, e.Text)
		return code, code.err
	}
	if len(res.Map) > 0 {
		if c, perr := sourcemap.Parse(rel, res.Map); perr == nil {
			code.consumer = c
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
	compileCount.Add(1)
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
