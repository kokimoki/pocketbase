package pages

import (
	"bytes"
	"fmt"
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
			if assetFn != nil && isRelativeAsset(dest) {
				if rewritten := assetFn(dest); rewritten != dest {
					node.Destination = []byte(rewritten)
				}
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
