package pages

import (
	"strconv"
	"strings"
)

type partKind int

const (
	partLiteral partKind = iota
	partCode
	partEsc
	partRaw
	partComment
)

type templatePart struct {
	kind partKind
	text string
	line int // 1-based source line of the first character of text / tag
}

// normalizeServerScripts rewrites <script server ...> code </script> blocks
// into <% code %> while preserving source line numbers.
func normalizeServerScripts(src string) string {
	if !strings.Contains(src, "<script") {
		return src
	}
	lower := strings.ToLower(src)
	var repls [][3]int // start, end, mode (0 open, 1 close)
	pos := 0
	for {
		idx := strings.Index(lower[pos:], "<script")
		if idx < 0 {
			break
		}
		start := pos + idx
		j := start + len("<script")
		// must be followed by whitespace
		if j < len(src) && !isSpace(src[j]) {
			pos = j
			continue
		}
		for j < len(src) && isSpace(src[j]) {
			j++
		}
		if !strings.HasPrefix(lower[j:], "server") {
			pos = j
			continue
		}
		j += len("server")
		for j < len(src) && isSpace(src[j]) {
			j++
		}
		headerEnd := -1
		if j < len(src) && src[j] == '>' {
			headerEnd = j + 1
		} else if strings.HasPrefix(src[j:], "<%-") || strings.HasPrefix(src[j:], "<%=") {
			cl := strings.Index(src[j:], "%>")
			if cl >= 0 {
				headerEnd = j + cl + 2
			}
		}
		if headerEnd < 0 {
			pos = j
			continue
		}
		closeIdx := strings.Index(lower[headerEnd:], "</script>")
		if closeIdx < 0 {
			pos = headerEnd
			continue
		}
		closeStart := headerEnd + closeIdx
		closeEnd := closeStart + len("</script>")
		repls = append(repls, [3]int{start, headerEnd, 0}, [3]int{closeStart, closeEnd, 1})
		pos = closeEnd
	}
	if len(repls) == 0 {
		return src
	}
	b := []byte(src)
	for i := len(repls) - 1; i >= 0; i-- {
		r := repls[i]
		open := r[2] == 0
		if open {
			for k := r[0]; k < r[1]; k++ {
				if b[k] != '\n' && b[k] != '\r' {
					b[k] = ' '
				}
			}
			b[r[0]] = '<'
			if r[0]+1 < r[1] {
				b[r[0]+1] = '%'
			}
		} else {
			for k := r[0]; k < r[1]; k++ {
				if b[k] != '\n' && b[k] != '\r' {
					b[k] = ' '
				}
			}
			b[r[0]] = '%'
			if r[0]+1 < r[1] {
				b[r[0]+1] = '>'
			}
		}
	}
	return string(b)
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func parseTemplate(raw string) ([]templatePart, error) {
	src := normalizeServerScripts(raw)
	var parts []templatePart
	line := 1
	litStart := 0
	litLine := 1
	i := 0
	n := len(src)

	flushLit := func(end int) {
		if end > litStart {
			text := src[litStart:end]
			if text != "" {
				parts = append(parts, templatePart{kind: partLiteral, text: text, line: litLine})
			}
		}
	}
	trimPrevLiteral := func() {
		for k := len(parts) - 1; k >= 0; k-- {
			if parts[k].kind == partLiteral {
				parts[k].text = strings.TrimRight(parts[k].text, " \t")
				if parts[k].text == "" {
					parts = append(parts[:k], parts[k+1:]...)
				}
				return
			}
			if parts[k].kind != partComment {
				return
			}
		}
	}

	for i < n {
		if src[i] == '<' && i+1 < n && src[i+1] == '%' {
			// <%% is EJS's literal <%
			if i+2 < n && src[i+2] == '%' {
				flushLit(i)
				// merge literal output into a literal part
				parts = append(parts, templatePart{kind: partLiteral, text: "<%", line: line})
				i += 3
				litStart = i
				litLine = line
				continue
			}
			flushLit(i)
			tagStart := i
			tagLine := line
			j := i + 2
			openTrim := false
			if j < n && src[j] == '_' {
				openTrim = true
				j++
			}
			kind := partCode
			if j < n {
				switch src[j] {
				case '=':
					kind = partEsc
					j++
				case '-':
					kind = partRaw
					j++
				case '#':
					kind = partComment
					j++
				}
			}
			// compute line of code start
			codeLine := tagLine + strings.Count(src[tagStart:j], "\n")
			closeRel := strings.Index(src[j:], "%>")
			if closeRel < 0 {
				return nil, &templateSyntaxError{line: tagLine, msg: "unterminated <% tag"}
			}
			closePos := j + closeRel
			dashTrim := false
			underTrim := false
			codeEnd := closePos
			if closePos > j && src[closePos-1] == '-' {
				dashTrim = true
				codeEnd = closePos - 1
			} else if closePos > j && src[closePos-1] == '_' {
				underTrim = true
				codeEnd = closePos - 1
			}
			text := src[j:codeEnd]
			if kind == partCode && strings.HasPrefix(text, "\n") {
				// a <script server> block opened on its own line starts with a newline;
				// JS doesn't care.
			}
			if openTrim {
				trimPrevLiteral()
			}
			if kind != partComment {
				parts = append(parts, templatePart{kind: kind, text: text, line: codeLine})
			}
			end := closePos + 2
			if dashTrim {
				if end < n && src[end] == '\r' && end+1 < n && src[end+1] == '\n' {
					end += 2
				} else if end < n && src[end] == '\n' {
					end++
				}
			} else if underTrim {
				for end < n && (src[end] == ' ' || src[end] == '\t') {
					end++
				}
			}
			line += strings.Count(src[tagStart:end], "\n")
			i = end
			litStart = i
			litLine = line
			continue
		}
		if src[i] == '\n' {
			line++
		}
		i++
	}
	flushLit(n)
	// merge adjacent literals
	var merged []templatePart
	for _, p := range parts {
		if p.kind == partLiteral && len(merged) > 0 && merged[len(merged)-1].kind == partLiteral {
			merged[len(merged)-1].text += p.text
			continue
		}
		merged = append(merged, p)
	}
	return merged, nil
}

type templateSyntaxError struct {
	line int
	msg  string
}

func (e *templateSyntaxError) Error() string {
	return "line " + strconv.Itoa(e.line) + ": " + e.msg
}

type lineMapBuilder struct {
	lines []int
}

func (b *lineMapBuilder) addLine(text string, srcLine int) {
	// text should not contain newlines; callers split first.
	b.lines = append(b.lines, srcLine)
	_ = text
}

func generateTemplate(parts []templatePart) (string, []int) {
	var out strings.Builder
	var mapLines []int
	addLine := func(text string, srcLine int) {
		out.WriteString(text)
		out.WriteByte('\n')
		mapLines = append(mapLines, srcLine)
	}
	addMapped := func(text string, startSrcLine int) {
		text = strings.TrimSuffix(text, "\n")
		chunks := strings.Split(text, "\n")
		for idx, ch := range chunks {
			addLine(ch, startSrcLine+idx)
		}
	}
	addLine("(function(__scope, __emit, __esc, __raw) {", 0)
	addLine("with (__scope) {", 0)
	for _, part := range parts {
		switch part.kind {
		case partLiteral:
			addLine("__emit("+strconv.Quote(part.text)+");", part.line)
		case partComment:
			// nothing
		case partCode:
			addMapped(part.text+"\n", part.line)
		case partEsc:
			expr := part.text
			// preserve newlines so line mapping stays close
			addMapped("__emit(__esc("+expr+"));", part.line)
		case partRaw:
			expr := part.text
			if strings.TrimSpace(expr) == "slot" {
				expr = "slot()"
			}
			addMapped("__emit(__raw("+expr+"));", part.line)
		}
	}
	addLine("}", 0)
	addLine("})", 0)
	return out.String(), mapLines
}
