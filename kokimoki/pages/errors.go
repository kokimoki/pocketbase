package pages

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
)

func (rt *pageRuntime) renderErrorResponse(pe *pageError) {
	if pe == nil {
		return
	}
	if pe.status == 0 {
		pe.status = 500
	}
	rt.p.logPageError(rt.state, pe)

	var allow string
	if rt.state.resp != nil {
		allow = rt.state.resp.headers.Get("Allow")
	}
	rt.state.resp = newPageResponse()
	if allow != "" {
		rt.state.resp.headers.Set("Allow", allow)
	}

	e := rt.state.e
	isEndpoint := rt.state.route != nil && rt.state.route.kind == routeEndpoint
	htmlFirst := e != nil && acceptPrefersHTML(e.Request.Header.Get("Accept"))
	dev := rt.p.app != nil && rt.p.app.IsDev()

	// Outside dev mode, visitors get only the generic error (plus the app's
	// +error page when present). No file names, line numbers, stack traces or
	// internal messages ever leave the server.
	display := pe
	if !dev && pe.status >= 500 {
		display = &pageError{status: pe.status, message: "Something went wrong"}
	}

	if isEndpoint && !htmlFirst {
		rt.writeJSONError(display.status, display.message)
		return
	}
	if dev && pe.status >= 500 {
		rt.writeBuiltinErrorPage(pe, true)
		return
	}

	if rt.state.table != nil && rt.state.table.errorTmpl != nil && (display.status != 405 || !isEndpoint) {
		if rt.renderErrorTemplate(rt.state.table.errorTmpl, display) {
			return
		}
	}

	if isEndpoint {
		// HTML requested but no +error page (or +error failed).
		rt.writeBuiltinErrorPage(display, dev)
		return
	}
	if display.status >= 500 {
		rt.writeBuiltinErrorPage(display, false)
		return
	}
	// httpError on a page without +error.
	rt.state.resp.status = display.status
	rt.state.resp.headers.Set("Content-Type", "text/html; charset=utf-8")
	rt.state.resp.body = "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>" +
		fmt.Sprintf("%d", display.status) + "</title></head><body><h1>" +
		fmt.Sprintf("%d", display.status) + "</h1><p>" + html.EscapeString(display.message) + "</p></body></html>"
	rt.state.resp.sent = true
}

// logPageError writes the full internal error exactly once at error level with
// structured request context. Only this log record carries file/line/stack.
func (p *Pages) logPageError(state *requestState, pe *pageError) {
	if pe == nil || p.logger == nil {
		return
	}
	method, reqPath, routeFile := "", "", ""
	if state != nil {
		if state.e != nil && state.e.Request != nil {
			method = state.e.Request.Method
			reqPath = state.e.Request.URL.Path
		}
		if state.route != nil {
			routeFile = state.route.file
		} else if state.table != nil {
			if state.is404 && state.table.notFoundTmpl != nil {
				routeFile = state.table.notFoundTmpl.file
			} else if state.isError && state.table.errorTmpl != nil {
				routeFile = state.table.errorTmpl.file
			}
		}
		if routeFile == "" {
			routeFile = state.path
		}
	}
	if routeFile == "" {
		routeFile = pe.file
	}
	attrs := []any{
		slog.Int("status", pe.status),
		slog.String("method", method),
		slog.String("path", reqPath),
		slog.String("route_file", routeFile),
		slog.String("file", pe.file),
		slog.Int("line", pe.line),
		slog.String("message", pe.message),
	}
	if stack := errorStack(pe.cause); stack != "" {
		attrs = append(attrs, slog.String("stack", stack))
	}
	errText := pe.message
	if pe.cause != nil {
		errText = pe.cause.Error()
	}
	attrs = append(attrs, slog.String("error", errText))
	p.logger.Error("[pages] request failed", attrs...)
}

func errorStack(cause error) string {
	if cause == nil {
		return ""
	}
	var ex *goja.Exception
	if errors.As(cause, &ex) {
		s := strings.TrimSpace(ex.String())
		if s == "" {
			s = strings.TrimSpace(ex.Error())
		}
		return s
	}
	return ""
}

// renderRequestError renders an error response inside a borrowed runtime.
func (p *Pages) renderRequestError(vm *goja.Runtime, state *requestState, pe *pageError) {
	rt := &pageRuntime{state: state, p: p, vm: vm}
	rt.renderErrorResponse(pe)
}

func (rt *pageRuntime) writeJSONError(status int, message string) {
	payload := struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
	}{Status: status, Message: message}
	raw, _ := json.Marshal(payload)
	rt.state.resp.status = status
	rt.state.resp.headers.Set("Content-Type", "application/json")
	rt.state.resp.body = string(raw)
	rt.state.resp.sent = true
}

func (rt *pageRuntime) writeBuiltinErrorPage(pe *pageError, detailed bool) {
	rt.state.resp.headers.Set("Content-Type", "text/html; charset=utf-8")
	rt.state.resp.status = pe.status
	if !detailed {
		if pe.status >= 500 {
			rt.state.resp.body = "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>Error</title></head><body><h1>Something went wrong</h1></body></html>"
		} else {
			rt.state.resp.body = "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>" +
				fmt.Sprintf("%d", pe.status) + "</title></head><body><h1>" +
				fmt.Sprintf("%d", pe.status) + "</h1><p>" + html.EscapeString(pe.message) + "</p></body></html>"
		}
		rt.state.resp.sent = true
		return
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>Error</title></head><body>")
	b.WriteString("<h1>Something went wrong</h1><pre>")
	b.WriteString(html.EscapeString(pe.message))
	b.WriteString("\n")
	if pe.file != "" {
		if pe.line > 0 {
			b.WriteString(fmt.Sprintf("%s: line %d\n", html.EscapeString(pe.file), pe.line))
		} else {
			b.WriteString(html.EscapeString(pe.file) + "\n")
		}
	}
	if ex, ok := pe.cause.(*goja.Exception); ok {
		trimmed := trimStack(ex, rt.state.table)
		if trimmed != "" {
			b.WriteString(html.EscapeString(trimmed))
		}
	}
	b.WriteString("</pre></body></html>")
	rt.state.resp.body = b.String()
	rt.state.resp.sent = true
}

func trimStack(ex *goja.Exception, table *routeTable) string {
	var b strings.Builder
	for _, fr := range ex.Stack() {
		name := fr.SrcName()
		if name == "" {
			continue
		}
		line := fr.Position().Line
		if table != nil {
			if tmpl, ok := table.templates[name]; ok && tmpl != nil {
				line = mapRuntimeTemplateLine(tmpl, line)
			} else if code, ok := table.code[name]; ok && code != nil {
				line = mapRuntimeCodeLine(code, line)
			}
		}
		if fr.FuncName() != "" {
			b.WriteString("at " + fr.FuncName() + " (" + name + ":" + fmt.Sprintf("%d", line) + ")\n")
		} else {
			b.WriteString("at " + name + ":" + fmt.Sprintf("%d", line) + "\n")
		}
	}
	return b.String()
}

func (rt *pageRuntime) renderErrorTemplate(tmpl *compiledTemplate, pe *pageError) bool {
	state := &requestState{
		p:       rt.p,
		table:   rt.state.table,
		e:       rt.state.e,
		route:   nil,
		path:    rt.state.path,
		params:  map[string]string{},
		resp:    rt.state.resp,
		errInfo: pe,
		isError: true,
	}
	er := &pageRuntime{
		state:         state,
		p:             rt.p,
		vm:            rt.vm,
		metaMap:       map[string]goja.Value{},
		slots:         map[string]string{},
		slotOverrides: map[string][]slotOverride{},
		routeDir:      "",
		routeFile:     tmpl.file,
		currentFile:   tmpl.file,
	}
	er.initContext(rt.vm)
	er.state.resp.status = pe.status
	out, err := er.renderTemplate(tmpl, "")
	if err != nil {
		er.state.resp = newPageResponse()
		rt.state.resp = er.state.resp
		return false
	}
	if er.state.resp.sent {
		// The error template sent its own response (res.html/json/redirect...).
		rt.state.resp = er.state.resp
		return true
	}
	if root := er.state.table.rootLayout; root != nil && root != tmpl {
		if wrapped, werr := er.renderTemplate(root, out); werr == nil {
			out = wrapped
		}
	}
	if er.state.resp.headers.Get("Content-Type") == "" {
		er.state.resp.headers.Set("Content-Type", "text/html; charset=utf-8")
	}
	er.state.resp.body = out
	er.state.resp.sent = true
	rt.state.resp = er.state.resp
	return true
}

func (rt *pageRuntime) renderNotFoundPage(tmpl *compiledTemplate) bool {
	pe := &pageError{status: 404, message: "Not found"}
	state := &requestState{
		p:       rt.p,
		table:   rt.state.table,
		e:       rt.state.e,
		route:   nil,
		path:    rt.state.path,
		params:  map[string]string{},
		resp:    rt.state.resp,
		errInfo: pe,
		is404:   true,
	}
	nr := &pageRuntime{
		state:         state,
		p:             rt.p,
		vm:            rt.vm,
		metaMap:       map[string]goja.Value{},
		slots:         map[string]string{},
		slotOverrides: map[string][]slotOverride{},
		routeDir:      "",
		routeFile:     tmpl.file,
		currentFile:   tmpl.file,
	}
	nr.initContext(rt.vm)
	nr.state.resp.status = 404
	var out string
	if tmpl.static {
		out = tmpl.staticOut
	} else {
		var err error
		out, err = nr.renderTemplate(tmpl, "")
		if err != nil {
			// A failing +404 template must be logged once and fall back to the
			// plain 404.
			nr.p.logPageError(state, nr.toPageError(err))
			return false
		}
	}
	if nr.state.resp.sent {
		rt.state.resp = nr.state.resp
		return true
	}
	if root := nr.state.table.rootLayout; root != nil && root != tmpl {
		if wrapped, werr := nr.renderTemplate(root, out); werr == nil {
			out = wrapped
		} else {
			nr.p.logPageError(state, nr.toPageError(werr))
		}
	}
	if nr.state.resp.headers.Get("Content-Type") == "" {
		nr.state.resp.headers.Set("Content-Type", "text/html; charset=utf-8")
	}
	nr.state.resp.body = out
	nr.state.resp.sent = true
	rt.state.resp = nr.state.resp
	return true
}

func acceptPrefersHTML(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	type item struct {
		mt string
		q  float64
		i  int
	}
	var items []item
	for idx, raw := range strings.Split(header, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parts := strings.Split(raw, ";")
		mt := strings.ToLower(strings.TrimSpace(parts[0]))
		q := 1.0
		for _, p := range parts[1:] {
			p = strings.TrimSpace(p)
			if strings.HasPrefix(strings.ToLower(p), "q=") {
				var f float64
				if _, err := fmt.Sscanf(p[2:], "%f", &f); err == nil {
					q = f
				}
			}
		}
		if q <= 0 {
			continue
		}
		items = append(items, item{mt: mt, q: q, i: idx})
	}
	if len(items) == 0 {
		return false
	}
	best := items[0]
	for _, it := range items[1:] {
		if it.q > best.q {
			best = it
		}
	}
	return best.mt == "text/html" || best.mt == "application/xhtml+xml" || strings.HasPrefix(best.mt, "text/html")
}

// executeNotFound runs the root middleware and renders +404 inside the root
// layout. Called within the borrowed runtime.
func (p *Pages) executeNotFound(vm *goja.Runtime, state *requestState) {
	state.resp = newPageResponse()
	state.is404 = true
	rt := &pageRuntime{
		state:         state,
		p:             p,
		vm:            vm,
		metaMap:       map[string]goja.Value{},
		slots:         map[string]string{},
		slotOverrides: map[string][]slotOverride{},
		routeDir:      "",
		currentFile:   state.table.notFoundTmpl.file,
		routeFile:     state.table.notFoundTmpl.file,
	}
	rt.initContext(vm)
	mids := []string{}
	if state.table.rootMiddleware != nil {
		mids = append(mids, state.table.rootMiddleware.file)
	}
	final := func() error {
		if !rt.renderNotFoundPage(state.table.notFoundTmpl) {
			rt.state.resp.status = 404
			rt.state.resp.headers.Set("Content-Type", "text/html; charset=utf-8")
			rt.state.resp.body = "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>404</title></head><body><h1>Not found</h1></body></html>"
			rt.state.resp.sent = true
		}
		return nil
	}
	err := rt.runMiddlewareChain(mids, 0, final)
	if err != nil {
		rt.renderErrorResponse(rt.toPageError(err))
	}
}

var _ = core.RequestEvent{}
