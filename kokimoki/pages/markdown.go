package pages

import (
	"bytes"
	"fmt"
	stdhtml "html"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"gopkg.in/yaml.v3"
)

func splitFrontMatter(src string) (string, map[string]any, error) {
	// Normalise CRLF only for detection but keep original line endings intact.
	if !strings.HasPrefix(src, "---") {
		return src, nil, nil
	}
	afterDashes := src[3:]
	if len(afterDashes) > 0 && afterDashes[0] != '\n' && afterDashes[0] != '\r' {
		return src, nil, nil
	}
	lines := strings.SplitAfter(src, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r\n") != "---" {
		return src, nil, nil
	}
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		t := strings.TrimRight(lines[i], "\r\n")
		if t == "---" || t == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return src, nil, fmt.Errorf("unterminated front matter")
	}
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:endIdx], "")), &fm); err != nil {
		return src, nil, err
	}
	// Blank out the front matter lines while keeping line numbering intact.
	var body strings.Builder
	for i := 0; i <= endIdx; i++ {
		for _, r := range lines[i] {
			if r == '\n' {
				body.WriteByte('\n')
			}
		}
	}
	for i := endIdx + 1; i < len(lines); i++ {
		body.WriteString(lines[i])
	}
	return body.String(), fm, nil
}

var markdownEngine = func() goldmark.Markdown {
	return goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithRendererOptions(html.WithUnsafe()),
	)
}()

// renderMarkdown renders GFM markdown. assetFn may return a rewritten URL for
// relative image destinations.
func renderMarkdown(src []byte, assetFn func(string) string) (string, error) {
	doc := markdownEngine.Parser().Parse(text.NewReader(src))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Heading:
			slug := headingSlug(node, src)
			if slug != "" {
				node.SetAttributeString("id", []byte(slug))
			}
		case *ast.Image:
			dest := string(node.Destination)
			if dangerousURL(dest, true) {
				node.Destination = []byte("#")
				break
			}
			if assetFn != nil && isRelativeAsset(dest) {
				if rewritten := assetFn(dest); rewritten != dest {
					node.Destination = []byte(rewritten)
				}
			}
		case *ast.Link:
			dest := string(node.Destination)
			if dangerousURL(dest, false) {
				node.Destination = []byte("#")
			}
		}
		return ast.WalkContinue, nil
	})
	var buf bytes.Buffer
	if err := markdownEngine.Renderer().Render(&buf, src, doc); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// spliceMarkdownEscapes replaces template escape placeholders in rendered
// HTML with their HTML-escaped values. It never re-runs Markdown or HTML
// parsing on the values. If a placeholder ended up in a URL attribute (because
// the template tag was used inside a Markdown link destination or raw HTML
// attribute) a dangerous URL scheme is neutralised.
func spliceMarkdownEscapes(htmlOut, prefix string, values []string) string {
	if len(values) == 0 || !strings.Contains(htmlOut, prefix) {
		return htmlOut
	}
	var b strings.Builder
	inTag := false
	quote := byte(0)
	attrStart := -1
	urlAttr := false
	var attrName strings.Builder
	updateState := func(chunk string) {
		for i := 0; i < len(chunk); i++ {
			c := chunk[i]
			if !inTag {
				if c == '<' {
					inTag = true
					quote = 0
					attrStart = -1
					attrName.Reset()
					urlAttr = false
				}
				continue
			}
			if c == '>' && quote == 0 {
				inTag = false
				attrStart = -1
				continue
			}
			if quote != 0 {
				if c == quote {
					quote = 0
					attrStart = -1
				}
				continue
			}
			if c == '"' || c == '\'' {
				quote = c
				attrStart = i
				name := strings.ToLower(strings.TrimSpace(attrName.String()))
				urlAttr = name == "href" || name == "src" || name == "action" || name == "formaction" || name == "xlink:href"
				attrName.Reset()
				continue
			}
			if c == '=' {
				continue
			}
			if isSpace(c) || c == '/' {
				if attrStart < 0 {
					attrName.Reset()
				}
				continue
			}
			if attrStart < 0 {
				attrName.WriteByte(c)
			}
		}
	}
	pos := 0
	for {
		idx := strings.Index(htmlOut[pos:], prefix)
		if idx < 0 {
			updateState(htmlOut[pos:])
			b.WriteString(htmlOut[pos:])
			break
		}
		idx += pos
		updateState(htmlOut[pos:idx])
		b.WriteString(htmlOut[pos:idx])
		j := idx + len(prefix)
		num := 0
		digits := 0
		for j < len(htmlOut) && htmlOut[j] >= '0' && htmlOut[j] <= '9' {
			num = num*10 + int(htmlOut[j]-'0')
			j++
			digits++
		}
		if j >= len(htmlOut) || htmlOut[j] != 'X' || digits == 0 || num >= len(values) {
			b.WriteString(htmlOut[idx : idx+len(prefix)])
			pos = idx + len(prefix)
			continue
		}
		j++
		val := values[num]
		if inTag && quote != 0 && urlAttr && dangerousURL(val, false) {
			val = "#"
		}
		b.WriteString(val)
		pos = j
	}
	return b.String()
}

func dangerousURL(dest string, isImage bool) bool {
	s := stdhtml.UnescapeString(strings.TrimSpace(dest))
	var b strings.Builder
	for _, r := range s {
		if r > 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	lower := strings.ToLower(b.String())
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "vbscript:") {
		return true
	}
	if strings.HasPrefix(lower, "data:") {
		if isImage && strings.HasPrefix(lower, "data:image/") {
			return false
		}
		return true
	}
	return false
}

func isRelativeAsset(dest string) bool {
	if dest == "" {
		return false
	}
	lower := strings.ToLower(dest)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(dest, "//") || strings.HasPrefix(dest, "data:") ||
		strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "#") ||
		strings.HasPrefix(dest, "mailto:") {
		return false
	}
	return true
}

func headingSlug(h *ast.Heading, src []byte) string {
	var text strings.Builder
	_ = ast.Walk(h, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if t, ok := n.(*ast.Text); ok {
			text.Write(t.Segment.Value(src))
		} else if s, ok := n.(*ast.String); ok {
			text.Write(s.Value)
		}
		return ast.WalkContinue, nil
	})
	return slugify(text.String())
}

func slugify(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// keep parser import used (parser.Option type references).
var _ parser.Option
