package pages

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/dop251/goja"
)

type pageResponse struct {
	status      int
	headers     http.Header
	cookies     []*http.Cookie
	body        string
	fileRel     string
	fileFS      fs.FS
	sent        bool
	skipLayouts bool
	sealed      atomic.Bool
}

func (r *pageResponse) clone() *pageResponse {
	if r == nil {
		return nil
	}
	c := &pageResponse{
		status:      r.status,
		headers:     http.Header{},
		body:        r.body,
		fileRel:     r.fileRel,
		fileFS:      r.fileFS,
		sent:        r.sent,
		skipLayouts: r.skipLayouts,
	}
	for k, vals := range r.headers {
		c.headers[k] = append([]string(nil), vals...)
	}
	if len(r.cookies) > 0 {
		c.cookies = make([]*http.Cookie, len(r.cookies))
		for i, ck := range r.cookies {
			if ck == nil {
				continue
			}
			cp := *ck
			c.cookies[i] = &cp
		}
	}
	return c
}

func newPageResponse() *pageResponse {
	return &pageResponse{headers: http.Header{}}
}

type pageError struct {
	status  int
	message string
	file    string
	line    int
	cause   error
}

func (e *pageError) Error() string { return e.message }

func newPageError(status int, message, file string, line int) *pageError {
	if status == 0 {
		status = 500
	}
	return &pageError{status: status, message: message, file: file, line: line}
}

type requestState struct {
	p       *Pages
	table   *routeTable
	e       *core.RequestEvent
	route   *routeEntry
	path    string
	params  map[string]string
	resp    *pageResponse
	errInfo *pageError
	is404   bool
	isError bool
}

type slotOverride struct {
	name    string
	value   string
	existed bool
}

type pageRuntime struct {
	state *requestState
	p     *Pages
	vm    *goja.Runtime

	ctxObj    *goja.Object
	ctxVal    goja.Value
	dataObj   *goja.Object
	dataVal   goja.Value
	resObj    *goja.Object
	reqObj    *goja.Object
	paramsObj *goja.Object

	metaMap map[string]goja.Value

	slots         map[string]string
	slotOverrides map[string][]slotOverride

	buffers []*strings.Builder

	currentFile  string
	routeDir     string
	routeFile    string
	innerContent string

	includeDepth     int
	requireDepth     int
	currentLocalsObj *goja.Object

	reqBodyLoaded     bool
	reqBodyVal        goja.Value
	reqBodyErr        goja.Value
	httpCookiesLoaded bool
	httpCookies       map[string]string
	abortError        *pageError
}

func (rt *pageRuntime) resp() *pageResponse { return rt.state.resp }

func (rt *pageRuntime) writableResp() *pageResponse {
	r := rt.resp()
	if r == nil || r.sealed.Load() {
		panic(rt.vm.NewTypeError("pages: ctx.res is no longer usable after the request completed"))
	}
	return r
}

func validHTTPStatus(s int) bool { return s >= 100 && s <= 999 }

func (rt *pageRuntime) clearInterrupt() {
	if rt.vm != nil {
		rt.vm.ClearInterrupt()
	}
}

func (rt *pageRuntime) requestScheme() string {
	if rt.p != nil && rt.p.cfg.Scheme != nil && rt.state != nil && rt.state.e != nil && rt.state.e.Request != nil {
		if s := strings.ToLower(strings.TrimSpace(rt.p.cfg.Scheme(rt.state.e.Request))); s != "" {
			s = strings.TrimSuffix(s, "://")
			return s
		}
	}
	if rt.state != nil && rt.state.e != nil && rt.state.e.IsTLS() {
		return "https"
	}
	return "http"
}

// executeRequest runs a matched page/endpoint route inside a borrowed runtime.
func (p *Pages) executeRequest(vm *goja.Runtime, state *requestState) {
	state.resp = newPageResponse()
	rt := &pageRuntime{
		state:         state,
		p:             p,
		vm:            vm,
		metaMap:       map[string]goja.Value{},
		slots:         map[string]string{},
		slotOverrides: map[string][]slotOverride{},
		routeDir:      parentDir(state.route.file),
		routeFile:     state.route.file,
		currentFile:   state.route.file,
	}
	rt.initContext(vm)

	// Markdown front matter becomes ctx.meta before middleware/handlers run.
	if state.route.tmpl != nil && state.route.tmpl.isMarkdown {
		rt.applyFrontMatter(state.route.tmpl.frontMatter)
	}

	var final func() error
	if state.route.kind == routeEndpoint {
		final = func() error { return rt.runEndpoint() }
	} else {
		final = func() error { return rt.runPage() }
	}

	err := rt.runMiddlewareChain(state.route.middlewares, 0, final)
	if err != nil {
		rt.renderErrorResponse(rt.toPageError(err))
	}
}

func (rt *pageRuntime) runMiddlewareChain(files []string, idx int, final func() error) error {
	if rt.resp().sent {
		return nil
	}
	if idx >= len(files) {
		return final()
	}
	file := files[idx]
	code := rt.state.table.code[file]
	if code == nil {
		return rt.runMiddlewareChain(files, idx+1, final)
	}
	exports, err := rt.getCodeModule(code)
	if err != nil {
		return err
	}
	obj, ok := exports.(*goja.Object)
	if !ok {
		return newPageError(500, fmt.Sprintf("middleware %s does not export a function", file), file, 0)
	}
	fn, ok := goja.AssertFunction(obj)
	if !ok {
		// ESM default export normalization already unwraps default functions.
		if def := obj.Get("default"); def != nil && !goja.IsUndefined(def) {
			fn, ok = goja.AssertFunction(def)
		}
	}
	if !ok {
		return newPageError(500, fmt.Sprintf("middleware %s does not export a function", file), file, 0)
	}
	called := false
	var nextErr error
	nextFn := func(call goja.FunctionCall) goja.Value {
		if called {
			panic(rt.vm.NewTypeError("next() called more than once"))
		}
		called = true
		nextErr = rt.runMiddlewareChain(files, idx+1, final)
		if nextErr != nil {
			panic(rt.toJSThrowable(nextErr))
		}
		if rt.resp().sent {
			return rt.resObj
		}
		return goja.Undefined()
	}
	mwRes, callErr := fn(goja.Undefined(), rt.ctxVal, rt.vm.ToValue(nextFn))
	if callErr != nil {
		pe := rt.toPageError(callErr)
		if pe.file == "" {
			pe.file = file
		}
		return pe
	}
	if isThenable(mwRes) {
		return newPageError(500, "pages are synchronous on this platform: middleware returned a Promise/thenable", file, 1)
	}
	if rt.resp().sent {
		return nil
	}
	if !called {
		return newPageError(500, fmt.Sprintf("middleware %s returned without calling next() or sending a response", file), file, 0)
	}
	return nextErr
}

func (rt *pageRuntime) runPage() error {
	if code := rt.state.route.code; code != nil {
		if err := rt.runPageCode(code); err != nil {
			return err
		}
	}
	if rt.resp().sent {
		return nil
	}
	tmpl := rt.state.route.tmpl
	if tmpl == nil {
		return newPageError(500, "page has no template", rt.state.route.file, 0)
	}
	out, err := rt.renderTemplate(tmpl, "")
	if err != nil {
		return err
	}
	if rt.resp().sent {
		return nil
	}
	contentType := rt.resp().headers.Get("Content-Type")
	isHTML := contentType == "" || strings.HasPrefix(strings.ToLower(contentType), "text/html")
	if !rt.resp().skipLayouts && isHTML {
		for i := len(rt.state.route.layouts) - 1; i >= 0; i-- {
			layout := rt.state.table.layouts[rt.state.route.layouts[i]]
			if layout == nil {
				layout = rt.state.table.templates[rt.state.route.layouts[i]]
			}
			if layout == nil {
				continue
			}
			out, err = rt.renderTemplate(layout, out)
			if err != nil {
				return err
			}
			if rt.resp().sent {
				return nil
			}
		}
	}
	if rt.resp().headers.Get("Content-Type") == "" {
		rt.resp().headers.Set("Content-Type", "text/html; charset=utf-8")
	}
	rt.resp().body = out
	rt.resp().sent = true
	return nil
}

func (rt *pageRuntime) runPageCode(code *compiledCode) error {
	exports, err := rt.getCodeModule(code)
	if err != nil {
		return err
	}
	obj, ok := exports.(*goja.Object)
	if !ok {
		return newPageError(500, fmt.Sprintf("%s must export an object", code.file), code.file, 0)
	}
	if loadVal := getExport(obj, "load"); loadVal != nil {
		if err := rt.callHandler(loadVal, code, "load"); err != nil {
			return err
		}
	}
	if rt.resp().sent {
		return nil
	}
	method := strings.ToLower(rt.state.e.Request.Method)
	if method == "head" {
		method = "get"
	}
	allowed := map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true}
	if allowed[method] {
		if hv := getExport(obj, method); hv != nil {
			if err := rt.callHandler(hv, code, method); err != nil {
				return err
			}
		}
	}
	return nil
}

func getExport(obj *goja.Object, name string) goja.Value {
	if obj == nil {
		return nil
	}
	v := obj.Get(name)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	return v
}

func (rt *pageRuntime) callHandler(fnVal goja.Value, code *compiledCode, label string) error {
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		return newPageError(500, fmt.Sprintf("%s export %s is not a function", code.file, label), code.file, 0)
	}
	res, callErr := fn(goja.Undefined(), rt.ctxVal)
	if callErr != nil {
		return rt.toPageError(callErr)
	}
	if res != nil && !goja.IsUndefined(res) && !goja.IsNull(res) {
		if isThenable(res) {
			return newPageError(500, fmt.Sprintf("pages are synchronous on this platform: %s returned a Promise/thenable", label), code.file, 1)
		}
		if obj, ok := res.(*goja.Object); ok {
			// shallow-assign into ctx.data, like Object.assign
			assign := rt.vm.Get("Object").ToObject(rt.vm).Get("assign")
			assignFn, _ := goja.AssertFunction(assign)
			if assignFn != nil {
				_, _ = assignFn(goja.Undefined(), rt.dataVal, res)
			} else {
				for _, k := range obj.Keys() {
					rt.dataObj.Set(k, obj.Get(k))
				}
			}
		}
	}
	return nil
}

func (rt *pageRuntime) runEndpoint() error {
	code := rt.state.route.code
	if code == nil {
		return newPageError(500, "endpoint has no code", rt.state.route.file, 0)
	}
	exports, err := rt.getCodeModule(code)
	if err != nil {
		return err
	}
	obj, ok := exports.(*goja.Object)
	if !ok {
		return newPageError(500, fmt.Sprintf("%s must export an object", code.file), code.file, 0)
	}
	method := strings.ToLower(rt.state.e.Request.Method)
	if method == "head" {
		method = "get"
	}
	handlerVal := getExport(obj, method)
	methods := endpointMethods(obj)
	if handlerVal == nil || !isHTTPMethodHandler(method) {
		allow := strings.Join(methods, ", ")
		rt.resp().headers.Set("Allow", allow)
		return newPageError(405, "Method Not Allowed", rt.state.route.file, 0)
	}
	if loadVal := getExport(obj, "load"); loadVal != nil {
		if err := rt.callHandler(loadVal, code, "load"); err != nil {
			return err
		}
	}
	if rt.resp().sent {
		return nil
	}
	if err := rt.callHandler(handlerVal, code, method); err != nil {
		return err
	}
	if !rt.resp().sent {
		return newPageError(500, fmt.Sprintf("endpoint %s handler did not send a response", code.file), code.file, 0)
	}
	return nil
}

func isHTTPMethodHandler(m string) bool {
	switch m {
	case "get", "post", "put", "patch", "delete":
		return true
	}
	return false
}

func endpointMethods(obj *goja.Object) []string {
	order := []string{"get", "post", "put", "patch", "delete"}
	var out []string
	for _, m := range order {
		if v := getExport(obj, m); v != nil {
			if _, ok := goja.AssertFunction(v); ok {
				out = append(out, strings.ToUpper(m))
			}
		}
	}
	return out
}

func (rt *pageRuntime) applyFrontMatter(fm map[string]any) {
	if len(fm) == 0 {
		return
	}
	for k, v := range fm {
		// Front matter is the default: values set in code/middleware win.
		if _, exists := rt.metaMap[k]; exists {
			continue
		}
		// Each request gets its own copy so JS mutations never leak across
		// runtimes.
		rt.metaMap[k] = rt.vm.ToValue(deepCopyJSONValue(v))
	}
}

func deepCopyJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = deepCopyJSONValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = deepCopyJSONValue(vv)
		}
		return out
	default:
		return v
	}
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = normalizeYAMLValue(vv)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[fmt.Sprint(k)] = normalizeYAMLValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = normalizeYAMLValue(vv)
		}
		return out
	default:
		return v
	}
}

// ---------------------------------------------------------------------------
// Context object

func (rt *pageRuntime) initContext(vm *goja.Runtime) {
	rt.dataObj = vm.NewObject()
	rt.dataVal = rt.dataObj
	rt.paramsObj = vm.NewObject()
	for k, v := range rt.state.params {
		rt.paramsObj.Set(k, v)
	}

	rt.buildReqObj(vm)
	rt.buildResObj(vm)

	routeObj := vm.NewObject()
	routePath := "/"
	routeName := ""
	routeFile := ""
	if rt.state.route != nil {
		routePath = rt.state.route.pattern
		routeName = rt.state.route.name
		routeFile = rt.state.route.file
	} else if rt.state.path != "" {
		routePath = rt.state.path
		if rt.state.table != nil && rt.state.is404 && rt.state.table.notFoundTmpl != nil {
			routeName = "+404"
			routeFile = rt.state.table.notFoundTmpl.file
		} else if rt.state.table != nil && rt.state.isError && rt.state.table.errorTmpl != nil {
			routeName = "+error"
			routeFile = rt.state.table.errorTmpl.file
		}
	}
	routeObj.Set("path", routePath)
	routeObj.Set("name", routeName)
	routeObj.Set("file", routeFile)

	ctx := vm.NewObject()
	rt.ctxObj = ctx
	rt.ctxVal = ctx

	appVal := vm.Get("$app")
	if appVal == nil {
		appVal = goja.Undefined()
	}
	ctx.Set("app", appVal)
	ctx.Set("data", rt.dataVal)
	ctx.Set("params", rt.paramsObj)
	ctx.Set("route", routeObj)
	ctx.Set("req", rt.reqObj)
	ctx.Set("res", rt.resObj)
	ctx.Set("dev", rt.p.app.IsDev())

	metaFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) >= 2 {
			key := call.Argument(0).String()
			rt.metaMap[key] = call.Argument(1)
			return call.Argument(1)
		}
		key := call.Argument(0).String()
		if v, ok := rt.metaMap[key]; ok {
			return v
		}
		if len(call.Arguments) == 0 {
			obj := vm.NewObject()
			for k, v := range rt.metaMap {
				obj.Set(k, v)
			}
			return obj
		}
		return goja.Undefined()
	})
	ctx.Set("meta", metaFn)

	assetFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		p := call.Argument(0).String()
		cur := rt.currentFile
		if cur == "" {
			cur = rt.routeFile
		}
		return vm.ToValue(rt.state.table.assetURL(p, cur))
	})
	ctx.Set("asset", assetFn)

	envFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		if rt.p.cfg.Env != nil {
			if v, ok := rt.p.cfg.Env(name); ok {
				return vm.ToValue(v)
			}
			return vm.ToValue("")
		}
		if v, ok := os.LookupEnv(name); ok {
			return vm.ToValue(v)
		}
		return vm.ToValue("")
	})
	ctx.Set("env", envFn)

	logObj := vm.NewObject()
	logFns := map[string]func(string){
		"debug": func(msg string) {
			if rt.p.app.IsDev() {
				rt.p.logger.Debug(msg)
			}
		},
		"info":  func(msg string) { rt.p.logger.Info(msg) },
		"warn":  func(msg string) { rt.p.logger.Warn(msg) },
		"error": func(msg string) { rt.p.logger.Error(msg) },
	}
	for name, fn := range logFns {
		fn := fn
		logObj.Set(name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			parts := make([]string, len(call.Arguments))
			for i, a := range call.Arguments {
				parts[i] = rt.logArg(a)
			}
			fn(strings.Join(parts, " "))
			return goja.Undefined()
		}))
	}
	ctx.Set("log", logObj)

	includeFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		var locals goja.Value = goja.Undefined()
		if len(call.Arguments) > 1 {
			locals = call.Argument(1)
		}
		out, err := rt.include(name, locals, rt.routeDir)
		if err != nil {
			panic(rt.toJSThrowable(err))
		}
		return vm.ToValue(out)
	})
	ctx.Set("include", includeFn)

	resolveFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		mode := "require"
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if opts, ok := call.Argument(1).(*goja.Object); ok {
				if mv := opts.Get("mode"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
					mode = mv.String()
				}
			}
		}
		v, err := rt.resolve(name, mode)
		if err != nil {
			panic(rt.toJSThrowable(err))
		}
		return v
	})
	ctx.Set("resolve", resolveFn)

	httpErrorFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		status := int(call.Argument(0).ToInteger())
		if status == 0 {
			status = 500
		}
		msg := ""
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			msg = call.Argument(1).String()
		}
		obj := newJSErrorObj(vm, status, msg, "", 0)
		return obj
	})
	ctx.Set("httpError", httpErrorFn)

	storeFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		if len(call.Arguments) >= 2 {
			stored, err := rt.storeJSONValue(call.Argument(1))
			if err != nil {
				panic(rt.vm.NewTypeError("ctx.store: value is not JSON-serialisable: %v", err))
			}
			rt.p.app.Store().Set(name, stored)
			return call.Argument(1)
		}
		v, ok := rt.p.app.Store().GetOk(name)
		if !ok || v == nil {
			return goja.Undefined()
		}
		// Store a JSON round-trip only: return a fresh copy each time so JS
		// cannot retain or mutate Go/runtime state.
		if raw, err := json.Marshal(v); err == nil {
			var cp any
			if json.Unmarshal(raw, &cp) == nil {
				return vm.ToValue(cp)
			}
		}
		return vm.ToValue(v)
	})
	ctx.Set("store", storeFn)

	// ctx.auth: read-only record from PocketBase's own request auth.
	if rt.state.e != nil && rt.state.e.Auth != nil {
		authVal := vm.ToValue(rt.state.e.Auth)
		_ = ctx.DefineAccessorProperty("auth", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			return authVal
		}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	} else {
		ctx.Set("auth", goja.Null())
	}

	// Error info in +error/+404.
	if rt.state.errInfo != nil {
		errObj := vm.NewObject()
		errObj.Set("status", rt.state.errInfo.status)
		errObj.Set("message", rt.state.errInfo.message)
		ctx.Set("error", errObj)
	}

	// Unsupported plugin/feature members refuse clearly when used.
	unsupportedGetter := func(feature string) goja.Value {
		return vm.ToValue(func(call goja.FunctionCall) goja.Value {
			panic(rt.vm.NewTypeError("pages: %s is not supported on this platform", feature))
		})
	}
	_ = ctx.DefineAccessorProperty("session", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		panic(rt.vm.NewTypeError("pages: ctx.session (cookie-session auth helpers) is not supported on this platform"))
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = ctx.DefineAccessorProperty("realtime", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		panic(rt.vm.NewTypeError("pages: ctx.realtime (realtime plugin) is not supported on this platform"))
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = ctx.DefineAccessorProperty("datastar", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		panic(rt.vm.NewTypeError("pages: ctx.datastar (Datastar plugin) is not supported on this platform"))
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	ctx.Set("flash", unsupportedGetter("ctx.flash() (flash messages)"))
	ctx.Set("pb", unsupportedGetter("ctx.pb() (the JS SDK client)"))
	ctx.Set("pagesDir", "")
}

func (rt *pageRuntime) storeJSONValue(v goja.Value) (any, error) {
	val, present, err := rt.toJSONCompatible(v, map[*goja.Object]bool{})
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, errors.New("undefined")
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (rt *pageRuntime) toJSONCompatible(v goja.Value, stack map[*goja.Object]bool) (any, bool, error) {
	if v == nil || goja.IsUndefined(v) {
		return nil, false, nil
	}
	if goja.IsNull(v) {
		return nil, true, nil
	}
	obj, isObj := v.(*goja.Object)
	if !isObj {
		ex := v.Export()
		switch x := ex.(type) {
		case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, nil:
			return x, true, nil
		default:
			_ = x
			return nil, false, fmt.Errorf("unsupported type %T", ex)
		}
	}
	if _, isFn := goja.AssertFunction(v); isFn {
		return nil, false, errors.New("functions cannot be stored")
	}
	if stack[obj] {
		return nil, false, errors.New("circular reference")
	}
	stack[obj] = true
	defer delete(stack, obj)
	class := obj.ClassName()
	switch class {
	case "Array":
		n := int(obj.Get("length").ToInteger())
		out := make([]any, n)
		for i := 0; i < n; i++ {
			item, present, err := rt.toJSONCompatible(obj.Get(itoa(int64(i))), stack)
			if err != nil {
				return nil, false, err
			}
			if present {
				out[i] = item
			}
		}
		return out, true, nil
	case "Date":
		toJSON := obj.Get("toJSON")
		if fn, ok := goja.AssertFunction(toJSON); ok {
			res, err := fn(obj)
			if err != nil {
				return nil, false, err
			}
			if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
				return nil, false, nil
			}
			return res.String(), true, nil
		}
		return nil, false, errors.New("invalid Date")
	case "Promise":
		return nil, false, errors.New("Promises cannot be stored")
	}
	out := map[string]any{}
	for _, k := range obj.Keys() {
		item, present, err := rt.toJSONCompatible(obj.Get(k), stack)
		if err != nil {
			return nil, false, err
		}
		if !present {
			continue
		}
		out[k] = item
	}
	return out, true, nil
}

func (rt *pageRuntime) logArg(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	if _, ok := v.(*goja.Object); ok {
		s, err := rt.jsonStringify(v)
		if err == nil {
			return s
		}
	}
	if errObj, ok := v.(*goja.Object); ok {
		if m := errObj.Get("message"); m != nil && !goja.IsUndefined(m) {
			return m.String()
		}
	}
	return v.String()
}

func (rt *pageRuntime) buildReqObj(vm *goja.Runtime) {
	req := vm.NewObject()
	rt.reqObj = req
	e := rt.state.e
	if e == nil {
		return
	}
	r := e.Request
	req.Set("method", r.Method)
	urlObj := vm.NewObject()
	scheme := rt.requestScheme()
	origin := scheme + "://" + r.Host
	search := ""
	if r.URL.RawQuery != "" {
		search = "?" + r.URL.RawQuery
	}
	urlObj.Set("origin", origin)
	urlObj.Set("pathname", r.URL.Path)
	urlObj.Set("search", search)
	urlObj.Set("href", origin+r.URL.RequestURI())
	req.Set("url", urlObj)

	req.Set("query", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		q := r.URL.Query()
		if len(call.Arguments) == 0 {
			obj := vm.NewObject()
			for k, vals := range q {
				if len(vals) > 0 {
					obj.Set(k, vals[0])
				}
			}
			return obj
		}
		name := call.Argument(0).String()
		all := false
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if opts, ok := call.Argument(1).(*goja.Object); ok {
				if av := opts.Get("all"); av != nil && av.ToBoolean() {
					all = true
				}
			}
		}
		vals := q[name]
		if all {
			arr := make([]any, len(vals))
			for i, v := range vals {
				arr[i] = v
			}
			return vm.ToValue(arr)
		}
		if len(vals) == 0 {
			return goja.Undefined()
		}
		return vm.ToValue(vals[0])
	}))

	req.Set("header", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return vm.ToValue(r.Header.Get(call.Argument(0).String()))
	}))

	req.Set("cookie", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		asJSON := false
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if opts, ok := call.Argument(1).(*goja.Object); ok {
				if jv := opts.Get("json"); jv != nil && jv.ToBoolean() {
					asJSON = true
				}
			}
		}
		cookies := rt.requestCookies()
		raw, ok := cookies[name]
		if !ok {
			return goja.Undefined()
		}
		decoded := decodeURIComponent(raw)
		if asJSON {
			parse := vm.Get("JSON").ToObject(vm).Get("parse")
			parseFn, ok := goja.AssertFunction(parse)
			if !ok {
				return goja.Undefined()
			}
			v, err := parseFn(goja.Undefined(), vm.ToValue(decoded))
			if err != nil {
				return goja.Undefined()
			}
			return v
		}
		return vm.ToValue(decoded)
	}))

	req.Set("cookies", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		obj := vm.NewObject()
		for k, v := range rt.requestCookies() {
			obj.Set(k, decodeURIComponent(v))
		}
		return obj
	}))

	req.Set("body", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if rt.reqBodyErr != nil {
			panic(rt.reqBodyErr)
		}
		if rt.reqBodyLoaded {
			return rt.reqBodyVal
		}
		val, err := rt.parseRequestBody()
		if err != nil {
			pe := &pageError{status: 400, message: fmt.Sprintf("ctx.req.body(): %s", err.Error())}
			rt.reqBodyErr = rt.toJSThrowable(pe)
			panic(rt.reqBodyErr)
		}
		rt.reqBodyLoaded = true
		rt.reqBodyVal = val
		return val
	}))

	req.Set("files", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		files, err := e.FindUploadedFiles(name)
		if err != nil || files == nil {
			files = []*filesystem.File{}
		}
		return vm.ToValue(files)
	}))

	req.Set("ip", e.RealIP())
	req.Set("event", vm.ToValue(e))
}

func (rt *pageRuntime) requestCookies() map[string]string {
	if rt.httpCookiesLoaded {
		return rt.httpCookies
	}
	rt.httpCookiesLoaded = true
	rt.httpCookies = map[string]string{}
	if rt.state.e == nil {
		return rt.httpCookies
	}
	for _, c := range rt.state.e.Request.Cookies() {
		rt.httpCookies[c.Name] = c.Value
	}
	return rt.httpCookies
}

func (rt *pageRuntime) parseRequestBody() (goja.Value, error) {
	e := rt.state.e
	if e == nil {
		return rt.vm.NewObject(), nil
	}
	r := e.Request
	if r.Body == nil || r.ContentLength == 0 {
		return rt.vm.NewObject(), nil
	}
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}
	switch {
	case strings.HasPrefix(contentType, "application/json"):
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		// restore for other readers (RereadableReadCloser handles most cases)
		_ = data
		var v any
		if len(strings.TrimSpace(string(data))) == 0 {
			return rt.vm.NewObject(), nil
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		return rt.vm.ToValue(v), nil
	case strings.HasPrefix(contentType, "application/x-www-form-urlencoded"):
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for k, vals := range r.PostForm {
			if len(vals) == 1 {
				m[k] = vals[0]
			} else if len(vals) > 1 {
				arr := make([]any, len(vals))
				for i, v := range vals {
					arr[i] = v
				}
				m[k] = arr
			}
		}
		return rt.vm.ToValue(m), nil
	case strings.HasPrefix(contentType, "multipart/form-data"):
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			return nil, err
		}
		m := map[string]any{}
		if r.MultipartForm != nil {
			for k, vals := range r.MultipartForm.Value {
				if len(vals) == 1 {
					m[k] = vals[0]
				} else if len(vals) > 1 {
					arr := make([]any, len(vals))
					for i, v := range vals {
						arr[i] = v
					}
					m[k] = arr
				}
			}
		}
		return rt.vm.ToValue(m), nil
	default:
		return rt.vm.NewObject(), nil
	}
}

func (rt *pageRuntime) buildResObj(vm *goja.Runtime) {
	res := vm.NewObject()
	rt.resObj = res
	resp := func() *pageResponse { return rt.writableResp() }

	res.Set("status", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		st := int(call.Argument(0).ToInteger())
		if !validHTTPStatus(st) {
			panic(rt.vm.NewTypeError("ctx.res.status: status must be between 100 and 999"))
		}
		resp().status = st
		return res
	}))
	res.Set("header", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		if len(call.Arguments) >= 2 {
			v := call.Argument(1)
			val := ""
			if !goja.IsUndefined(v) && !goja.IsNull(v) {
				val = v.String()
			}
			resp().headers.Set(name, val)
			return res
		}
		return vm.ToValue(resp().headers.Get(name))
	}))
	res.Set("cookie", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		rt.setCookieFromJS(call)
		return res
	}))
	res.Set("clearCookie", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		c := &http.Cookie{Name: name, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1, Expires: time.Unix(0, 0)}
		if rt.requestScheme() == "https" {
			c.Secure = true
		}
		if len(call.Arguments) > 1 {
			rt.applyCookieOptions(c, call.Argument(1))
		}
		resp().cookies = append(resp().cookies, c)
		return res
	}))
	res.Set("redirect", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		location := call.Argument(0).String()
		status := 302
		flashPresent := false
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			a := call.Argument(1)
			if obj, ok := a.(*goja.Object); ok {
				if sv := obj.Get("status"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
					status = int(sv.ToInteger())
				}
				if fv := obj.Get("flash"); fv != nil && !goja.IsUndefined(fv) && !goja.IsNull(fv) {
					flashPresent = true
				}
			} else {
				status = int(a.ToInteger())
			}
		}
		if flashPresent {
			panic(rt.vm.NewTypeError("pages: flash messages (redirect flash option) are not supported on this platform"))
		}
		if status < 300 || status > 399 {
			panic(rt.vm.NewTypeError("ctx.res.redirect: status must be a 3xx code"))
		}
		resp().headers.Set("Location", location)
		resp().status = status
		resp().sent = true
		resp().body = ""
		return res
	}))
	res.Set("json", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		status, data := statusAndData(call, rt.defaultStatus())
		if !validHTTPStatus(status) {
			panic(rt.vm.NewTypeError("ctx.res.json: status must be between 100 and 999"))
		}
		s, err := rt.jsonStringify(data)
		if err != nil {
			s = "null"
		}
		if resp().headers.Get("Content-Type") == "" {
			resp().headers.Set("Content-Type", "application/json")
		}
		resp().status = status
		resp().body = s
		resp().sent = true
		return res
	}))
	res.Set("html", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		status, data := statusAndData(call, rt.defaultStatus())
		if !validHTTPStatus(status) {
			panic(rt.vm.NewTypeError("ctx.res.html: status must be between 100 and 999"))
		}
		s := ""
		if data != nil && !goja.IsUndefined(data) && !goja.IsNull(data) {
			s = data.String()
		}
		if resp().headers.Get("Content-Type") == "" {
			resp().headers.Set("Content-Type", "text/html; charset=utf-8")
		}
		resp().status = status
		resp().body = s
		resp().sent = true
		return res
	}))
	res.Set("text", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		status, data := statusAndData(call, rt.defaultStatus())
		if !validHTTPStatus(status) {
			panic(rt.vm.NewTypeError("ctx.res.text: status must be between 100 and 999"))
		}
		s := ""
		if data != nil && !goja.IsUndefined(data) && !goja.IsNull(data) {
			s = data.String()
		}
		if resp().headers.Get("Content-Type") == "" {
			resp().headers.Set("Content-Type", "text/plain; charset=utf-8")
		}
		resp().status = status
		resp().body = s
		resp().sent = true
		return res
	}))
	res.Set("file", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		p := call.Argument(0).String()
		rel, ok := resolveFileInFS(rt.state.table.fsys, p)
		if !ok {
			panic(rt.vm.NewTypeError("ctx.res.file: path is not a file in pb_pages or escapes it: %s", p))
		}
		resp().fileRel = rel
		resp().fileFS = rt.state.table.fsys
		resp().sent = true
		return res
	}))
	res.Set("sse", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		panic(rt.vm.NewTypeError("pages: ctx.res.sse() (server-sent events/streaming) is not supported on this platform"))
	}))
	res.Set("layout", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 && !call.Argument(0).ToBoolean() {
			resp().skipLayouts = true
		} else {
			resp().skipLayouts = false
		}
		return res
	}))
	_ = res.DefineAccessorProperty("sent", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return vm.ToValue(resp().sent)
	}), nil, goja.FLAG_FALSE, goja.FLAG_TRUE)
}

func (rt *pageRuntime) defaultStatus() int {
	if s := rt.resp().status; s != 0 {
		return s
	}
	return 200
}

func statusAndData(call goja.FunctionCall, def int) (int, goja.Value) {
	if len(call.Arguments) >= 2 {
		if _, isNum := call.Argument(0).Export().(int64); isNum {
			return int(call.Argument(0).ToInteger()), call.Argument(1)
		}
		if _, isF := call.Argument(0).Export().(float64); isF {
			return int(call.Argument(0).ToInteger()), call.Argument(1)
		}
	}
	return def, call.Argument(0)
}

func (rt *pageRuntime) jsonStringify(v goja.Value) (string, error) {
	if v == nil || goja.IsUndefined(v) {
		return "", nil
	}
	JSON := rt.vm.Get("JSON")
	if JSON == nil {
		return "", errors.New("JSON not available")
	}
	fnVal := JSON.ToObject(rt.vm).Get("stringify")
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		return "", errors.New("JSON.stringify not callable")
	}
	res, err := fn(goja.Undefined(), v)
	if err != nil {
		return "", err
	}
	if goja.IsUndefined(res) {
		return "null", nil
	}
	return res.String(), nil
}

func (rt *pageRuntime) setCookieFromJS(call goja.FunctionCall) {
	name := call.Argument(0).String()
	val := call.Argument(1)
	raw := ""
	if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		if s, ok := val.Export().(string); ok {
			raw = s
		} else {
			s, err := rt.jsonStringify(val)
			if err != nil || s == "" {
				raw = val.String()
			} else {
				raw = s
			}
		}
	}
	c := &http.Cookie{Name: name, Value: encodeURIComponent(raw), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if rt.requestScheme() == "https" {
		c.Secure = true
	}
	if len(call.Arguments) > 2 {
		rt.applyCookieOptions(c, call.Argument(2))
	}
	r := rt.writableResp()
	r.cookies = append(r.cookies, c)
}

func (rt *pageRuntime) applyCookieOptions(c *http.Cookie, optVal goja.Value) {
	obj, ok := optVal.(*goja.Object)
	if !ok || goja.IsNull(optVal) || goja.IsUndefined(optVal) {
		return
	}
	if v := obj.Get("path"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		c.Path = v.String()
	}
	if v := obj.Get("domain"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		c.Domain = v.String()
	}
	if v := obj.Get("maxAge"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		c.MaxAge = int(v.ToInteger())
	}
	if v := obj.Get("expires"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		if t, ok := jsValueToTime(v); ok {
			c.Expires = t
		}
	}
	if v := obj.Get("httpOnly"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		c.HttpOnly = v.ToBoolean()
	}
	if v := obj.Get("secure"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		c.Secure = v.ToBoolean()
	}
	if v := obj.Get("sameSite"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		switch strings.ToLower(v.String()) {
		case "strict":
			c.SameSite = http.SameSiteStrictMode
		case "none":
			c.SameSite = http.SameSiteNoneMode
		case "lax":
			c.SameSite = http.SameSiteLaxMode
		}
	}
}

func jsValueToTime(v goja.Value) (time.Time, bool) {
	switch x := v.Export().(type) {
	case time.Time:
		return x, true
	case int64:
		return time.UnixMilli(x), true
	case float64:
		return time.UnixMilli(int64(x)), true
	case string:
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t, true
		}
		if t, err := http.ParseTime(x); err == nil {
			return t, true
		}
	}
	if obj, ok := v.(*goja.Object); ok {
		if fv := obj.Get("getTime"); fv != nil {
			if fn, ok := goja.AssertFunction(fv); ok {
				res, err := fn(obj)
				if err == nil && res != nil {
					return time.UnixMilli(res.ToInteger()), true
				}
			}
		}
	}
	if n, ok := v.Export().(int); ok {
		return time.UnixMilli(int64(n)), true
	}
	return time.Time{}, false
}

func encodeURIComponent(s string) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&15])
		}
	}
	return b.String()
}

func decodeURIComponent(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi := fromHex(s[i+1])
			lo := fromHex(s[i+2])
			if hi >= 0 && lo >= 0 {
				out = append(out, byte(hi<<4|lo))
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func fromHex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func isThenable(v goja.Value) bool {
	if v == nil || goja.IsNull(v) || goja.IsUndefined(v) {
		return false
	}
	obj, ok := v.(*goja.Object)
	if !ok {
		return false
	}
	then := obj.Get("then")
	if then == nil || goja.IsUndefined(then) || goja.IsNull(then) {
		return false
	}
	_, ok = goja.AssertFunction(then)
	return ok
}

var exactHTMLEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&#34;",
	"'", "&#39;",
)

func escapeHTML(s string) string {
	return exactHTMLEscaper.Replace(s)
}

func newJSErrorObj(vm *goja.Runtime, status int, message, file string, line int) *goja.Object {
	var obj *goja.Object
	if errCtor := vm.Get("Error"); errCtor != nil {
		if o, err := vm.New(errCtor, vm.ToValue(message)); err == nil && o != nil {
			obj = o
		}
	}
	if obj == nil {
		obj = vm.NewObject()
		obj.Set("message", message)
	}
	obj.Set("__pagesError", true)
	obj.Set("status", status)
	obj.Set("file", file)
	if line > 0 {
		obj.Set("line", line)
	}
	return obj
}

func (rt *pageRuntime) toJSThrowable(err error) goja.Value {
	if pe, ok := err.(*pageError); ok {
		return newJSErrorObj(rt.vm, pe.status, pe.message, pe.file, pe.line)
	}
	return newJSErrorObj(rt.vm, 500, err.Error(), "", 0)
}

func safeGetProperty(vm *goja.Runtime, obj *goja.Object, name string) (v goja.Value, ok bool) {
	if vm == nil || obj == nil {
		return nil, false
	}
	ex := vm.Try(func() {
		v = obj.Get(name)
		ok = v != nil && !goja.IsUndefined(v) && !goja.IsNull(v)
	})
	if ex != nil {
		return nil, false
	}
	return v, ok
}

func safeGetString(vm *goja.Runtime, obj *goja.Object, name string) (s string, ok bool) {
	v, present := safeGetProperty(vm, obj, name)
	if !present {
		return "", false
	}
	var out string
	if ex := vm.Try(func() { out = v.String() }); ex != nil {
		return "", false
	}
	return out, true
}

func safeGetBool(vm *goja.Runtime, obj *goja.Object, name string) (b bool, ok bool) {
	v, present := safeGetProperty(vm, obj, name)
	if !present {
		return false, false
	}
	var out bool
	if ex := vm.Try(func() { out = v.ToBoolean() }); ex != nil {
		return false, false
	}
	return out, true
}

func safeGetInt(vm *goja.Runtime, obj *goja.Object, name string) (n int, ok bool) {
	v, present := safeGetProperty(vm, obj, name)
	if !present {
		return 0, false
	}
	var out int64
	if ex := vm.Try(func() { out = v.ToInteger() }); ex != nil {
		return 0, false
	}
	return int(out), true
}

func safeValueString(vm *goja.Runtime, v goja.Value) (s string) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	if vm == nil {
		defer func() {
			if recover() != nil {
				s = ""
			}
		}()
		return v.String()
	}
	var out string
	if ex := vm.Try(func() { out = v.String() }); ex != nil {
		return ""
	}
	return out
}

func (rt *pageRuntime) toPageError(err error) *pageError {
	if err == nil {
		return nil
	}
	if pe, ok := err.(*pageError); ok {
		return pe
	}
	if rt.abortError != nil {
		return rt.abortError
	}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		v := ex.Value()
		pe := &pageError{status: 500, cause: err}
		if obj, ok := v.(*goja.Object); ok {
			if marker, _ := safeGetBool(rt.vm, obj, "__pagesError"); marker {
				if n, ok := safeGetInt(rt.vm, obj, "status"); ok {
					pe.status = n
				}
				if s, ok := safeGetString(rt.vm, obj, "message"); ok {
					pe.message = s
				}
				if s, ok := safeGetString(rt.vm, obj, "file"); ok {
					pe.file = s
				}
				if n, ok := safeGetInt(rt.vm, obj, "line"); ok {
					pe.line = n
				}
				if pe.message == "" {
					pe.message = ex.Error()
				}
				return pe
			}
			if s, ok := safeGetString(rt.vm, obj, "message"); ok && s != "" {
				pe.message = s
			} else {
				pe.message = safeValueString(rt.vm, v)
			}
		} else if v != nil && !goja.IsUndefined(v) {
			pe.message = safeValueString(rt.vm, v)
		} else {
			pe.message = ex.Error()
		}
		if pe.message == "" {
			pe.message = ex.Error()
		}
		// find first stack frame belonging to a pages source
		for _, fr := range ex.Stack() {
			name := fr.SrcName()
			if name == "" {
				continue
			}
			line := fr.Position().Line
			if tmpl, ok := rt.state.table.templates[name]; ok && tmpl != nil {
				pe.file = name
				pe.line = mapRuntimeTemplateLine(tmpl, line)
				break
			}
			if code, ok := rt.state.table.code[name]; ok && code != nil {
				pe.file = name
				pe.line = mapRuntimeCodeLine(code, line)
				break
			}
			if pe.file == "" {
				pe.file = name
				pe.line = line
			}
		}
		return pe
	}
	var iex *goja.InterruptedError
	if errors.As(err, &iex) {
		return &pageError{status: 500, message: fmt.Sprintf("pages: request interrupted: %v", iex.Value()), cause: err}
	}
	pe := newPageError(500, err.Error(), "", 0)
	pe.cause = err
	return pe
}

// ---------------------------------------------------------------------------
// Template execution, include, slots, asset and meta

func (rt *pageRuntime) renderTemplate(tmpl *compiledTemplate, inner string) (string, error) {
	if tmpl == nil {
		return "", newPageError(500, "template is missing", "", 0)
	}
	if tmpl.err != nil {
		return "", &pageError{status: 500, message: tmpl.err.Error(), file: tmpl.file}
	}
	if tmpl.program == nil {
		return "", newPageError(500, "template was not compiled", tmpl.file, 0)
	}
	tmplFn, err := rt.getTemplateFunc(tmpl)
	if err != nil {
		return "", err
	}
	vm := rt.vm

	// Build scope.
	scope := vm.NewObject()
	scope.Set("ctx", rt.ctxVal)
	scope.Set("data", rt.dataVal)
	scope.Set("params", rt.paramsObj)

	includeFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		name := call.Argument(0).String()
		var locals goja.Value = goja.Undefined()
		if len(call.Arguments) > 1 {
			locals = call.Argument(1)
		}
		out, err := rt.include(name, locals, parentDir(tmpl.file))
		if err != nil {
			panic(rt.toJSThrowable(err))
		}
		return vm.ToValue(out)
	})
	scope.Set("include", includeFn)

	slotFn := vm.ToValue(rt.slotFunc(vm))
	scope.Set("slot", slotFn)

	assetFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return vm.ToValue(rt.state.table.assetURL(call.Argument(0).String(), tmpl.file))
	})
	scope.Set("asset", assetFn)

	metaFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) >= 2 {
			key := call.Argument(0).String()
			rt.metaMap[key] = call.Argument(1)
			return call.Argument(1)
		}
		key := call.Argument(0).String()
		if v, ok := rt.metaMap[key]; ok {
			return v
		}
		return goja.Undefined()
	})
	scope.Set("meta", metaFn)

	requireFn := vm.ToValue(rt.makeRequire(tmpl.file))
	scope.Set("require", requireFn)

	locals := rt.templateLocalObj(vm)
	scope.Set("locals", locals)
	if locals != nil {
		for _, k := range locals.Keys() {
			scope.Set(k, locals.Get(k))
		}
	}

	markdownMode := tmpl.isMarkdown
	mdNonce := mdPlaceholderSeq.Add(1)
	mdPrefix := fmt.Sprintf("PAGESESC%dX", mdNonce)
	var mdValues []string
	nextPlaceholder := func(val string) string {
		token := fmt.Sprintf("%s%dX", mdPrefix, len(mdValues))
		mdValues = append(mdValues, val)
		return token
	}

	emit := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(rt.buffers) == 0 {
			return goja.Undefined()
		}
		v := call.Argument(0)
		s := ""
		if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
			s = v.String()
		}
		rt.buffers[len(rt.buffers)-1].WriteString(s)
		return goja.Undefined()
	})
	esc := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		v := call.Argument(0)
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			return vm.ToValue("")
		}
		if isThenable(v) {
			panic(vm.NewTypeError("pages are synchronous on this platform: template printed a Promise"))
		}
		escaped := escapeHTML(v.String())
		if markdownMode {
			return vm.ToValue(nextPlaceholder(escaped))
		}
		return vm.ToValue(escaped)
	})
	raw := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		v := call.Argument(0)
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			return vm.ToValue("")
		}
		if isThenable(v) {
			panic(vm.NewTypeError("pages are synchronous on this platform: template printed a Promise"))
		}
		return vm.ToValue(v.String())
	})

	buf := &strings.Builder{}
	rt.buffers = append(rt.buffers, buf)
	oldFile := rt.currentFile
	oldInner := rt.innerContent
	rt.currentFile = tmpl.file
	rt.innerContent = inner
	defer func() {
		rt.buffers = rt.buffers[:len(rt.buffers)-1]
		rt.currentFile = oldFile
		rt.innerContent = oldInner
	}()

	_, callErr := tmplFn(goja.Undefined(), scope, emit, esc, raw)
	if callErr != nil {
		return "", rt.toPageError(callErr)
	}
	out := buf.String()
	if tmpl.isMarkdown {
		htmlOut, err := renderMarkdown([]byte(out), func(dest string) string {
			return rt.state.table.assetURL(dest, tmpl.file)
		})
		if err != nil {
			return "", newPageError(500, fmt.Sprintf("%s: markdown: %v", tmpl.file, err), tmpl.file, 0)
		}
		out = spliceMarkdownEscapes(htmlOut, mdPrefix, mdValues)
	}
	return out, nil
}

func (rt *pageRuntime) templateLocalObj(vm *goja.Runtime) *goja.Object {
	if rt.currentLocalsObj != nil {
		return rt.currentLocalsObj
	}
	return vm.NewObject()
}

func (rt *pageRuntime) slotFunc(vm *goja.Runtime) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return vm.ToValue(rt.innerContent)
		}
		name := call.Argument(0).String()
		if len(call.Arguments) == 1 || goja.IsUndefined(call.Argument(1)) {
			return vm.ToValue(rt.readSlot(name))
		}
		content := call.Argument(1)
		fn, ok := goja.AssertFunction(content)
		if !ok {
			rt.slots[name] = content.String()
			return goja.Undefined()
		}
		old := rt.slotOverrides[name]
		prevVal := rt.readSlot(name)
		rt.slotOverrides[name] = append(old, slotOverride{name: name, value: prevVal, existed: true})
		buf := &strings.Builder{}
		rt.buffers = append(rt.buffers, buf)
		_, err := fn(goja.Undefined())
		rt.buffers = rt.buffers[:len(rt.buffers)-1]
		rt.slotOverrides[name] = old
		if err != nil {
			panic(rt.toJSThrowable(rt.toPageError(err)))
		}
		rt.slots[name] = buf.String()
		return goja.Undefined()
	}
}

func (rt *pageRuntime) readSlot(name string) string {
	if stack := rt.slotOverrides[name]; len(stack) > 0 {
		// While defining a new slot, reads return the previous content.
		return stack[len(stack)-1].value
	}
	return rt.slots[name]
}

func (rt *pageRuntime) include(name string, locals goja.Value, baseDir string) (string, error) {
	if rt.includeDepth >= 32 {
		return "", newPageError(500, fmt.Sprintf("include depth exceeds 32 levels: %s", name), rt.currentFile, 0)
	}
	rel, tmpl := rt.lookupTemplate(name, baseDir)
	if tmpl == nil {
		return "", newPageError(500, fmt.Sprintf("include: partial not found: %s", name), rt.currentFile, 0)
	}
	_ = rel
	rt.includeDepth++
	defer func() { rt.includeDepth-- }()
	oldLocals := rt.currentLocalsObj
	rt.currentLocalsObj = nil
	if locals != nil && !goja.IsUndefined(locals) && !goja.IsNull(locals) {
		if obj, ok := locals.(*goja.Object); ok {
			rt.currentLocalsObj = obj
		} else {
			// expose primitive? create object with value? keep empty
			rt.currentLocalsObj = rt.vm.NewObject()
		}
	}
	defer func() { rt.currentLocalsObj = oldLocals }()
	return rt.renderTemplate(tmpl, rt.innerContent)
}

func (rt *pageRuntime) lookupTemplate(name, baseDir string) (string, *compiledTemplate) {
	t := rt.state.table
	candidates := func(prefix string) []string {
		// exact then extension order
		var out []string
		out = append(out, prefix)
		for _, ext := range []string{".ets", ".ejs", ".md", ".jsx", ".tsx"} {
			out = append(out, prefix+ext)
		}
		return out
	}
	if strings.HasPrefix(name, "/") {
		rest := strings.TrimPrefix(name, "/")
		if !containsPrivateSegment(rest) {
			rest = "_private/" + rest
		}
		cand, ok := safeRelPath(rest)
		if !ok || !containsPrivateSegment(cand) {
			return "", nil
		}
		for _, c := range candidates(cand) {
			if e, ok := t.private[c]; ok && e.kind == "template" && e.tmpl != nil {
				return c, e.tmpl
			}
		}
		return "", nil
	}
	dir := baseDir
	for {
		prefix := name
		if dir != "" {
			prefix = dir + "/_private/" + name
		} else {
			prefix = "_private/" + name
		}
		if cand, ok := safeRelPath(prefix); ok {
			for _, c := range candidates(cand) {
				if e, ok := t.private[c]; ok && e.kind == "template" && e.tmpl != nil {
					return c, e.tmpl
				}
			}
		}
		if dir == "" {
			break
		}
		dir = parentDir(dir)
	}
	return "", nil
}

func containsPrivateSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "_private" {
			return true
		}
	}
	return false
}

func (rt *pageRuntime) getTemplateFunc(tmpl *compiledTemplate) (goja.Callable, error) {
	cache := rt.cache()
	key := "tpl:" + tmpl.file + "|" + tmpl.hash
	if v, ok := cache.get(key, tmpl.hash); ok {
		if fn, ok := goja.AssertFunction(v); ok {
			return fn, nil
		}
	}
	v, err := rt.vm.RunProgram(tmpl.program)
	if err != nil {
		return nil, rt.toPageError(err)
	}
	fn, ok := goja.AssertFunction(v)
	if !ok {
		return nil, newPageError(500, "template program did not return a function", tmpl.file, 0)
	}
	cache.set(key, tmpl.hash, v)
	return fn, nil
}

func (rt *pageRuntime) getCodeModule(code *compiledCode) (goja.Value, error) {
	if code == nil {
		return nil, newPageError(500, "code is missing", "", 0)
	}
	if code.err != nil {
		return nil, &pageError{status: 500, message: code.err.Error(), file: code.file}
	}
	if code.program == nil {
		return nil, newPageError(500, "code was not compiled", code.file, 0)
	}
	cache := rt.cache()
	key := "mod:" + code.file + "|" + code.hash
	if v, ok := cache.get(key, code.hash); ok {
		return v, nil
	}
	if rt.requireDepth > 64 {
		return nil, newPageError(500, "require depth exceeded", code.file, 0)
	}
	rt.requireDepth++
	defer func() { rt.requireDepth-- }()

	fnVal, err := rt.vm.RunProgram(code.program)
	if err != nil {
		return nil, rt.toPageError(err)
	}
	wrapper, ok := goja.AssertFunction(fnVal)
	if !ok {
		return nil, newPageError(500, "compiled code did not return a function", code.file, 0)
	}
	exports := rt.vm.NewObject()
	module := rt.vm.NewObject()
	module.Set("exports", exports)
	// Register the partial exports before evaluating the module so circular
	// require() sees the in-progress exports object (Node semantics).
	cache.setModule(key, code.hash, module, exports)
	requireFn := rt.vm.ToValue(rt.makeRequire(code.file))
	_, callErr := wrapper(goja.Undefined(),
		exports, module, requireFn,
		rt.vm.ToValue(code.file), rt.vm.ToValue(path.Dir(code.file)),
	)
	if callErr != nil {
		cache.del(key)
		return nil, rt.toPageError(callErr)
	}
	result := module.Get("exports")
	if result == nil || goja.IsUndefined(result) {
		result = exports
	}
	result = normalizeExports(result)
	cache.set(key, code.hash, result)
	return result, nil
}

func normalizeExports(v goja.Value) goja.Value {
	obj, ok := v.(*goja.Object)
	if !ok || obj == nil {
		return v
	}
	esm := obj.Get("__esModule")
	if esm != nil && !goja.IsUndefined(esm) && esm.ToBoolean() {
		if def := obj.Get("default"); def != nil && !goja.IsUndefined(def) && !goja.IsNull(def) {
			return def
		}
	}
	return v
}

// makeRequire returns a JS require() function bound to callerFile.
func (rt *pageRuntime) makeRequire(callerFile string) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		spec := call.Argument(0).String()
		if spec == "" {
			panic(rt.vm.NewTypeError("require: module name is required"))
		}
		v, err := rt.requireSpec(spec, callerFile)
		if err != nil {
			panic(rt.toJSThrowable(err))
		}
		return v
	}
}

func (rt *pageRuntime) requireSpec(spec, callerFile string) (goja.Value, error) {
	t := rt.state.table
	// Relative / rooted path.
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		base := parentDir(callerFile)
		joined := spec
		if base != "" {
			joined = base + "/" + spec
		}
		rel, ok := safeRelPath(joined)
		if !ok {
			return nil, newPageError(500, fmt.Sprintf("require: path escapes pb_pages: %s", spec), callerFile, 0)
		}
		return rt.requireFile(rel)
	}
	if strings.HasPrefix(spec, "/") {
		rel, ok := safeRelPath(spec)
		if !ok {
			return nil, newPageError(500, fmt.Sprintf("require: path escapes pb_pages: %s", spec), callerFile, 0)
		}
		return rt.requireFile(rel)
	}

	// 1. nearest _private/<name> walking up from caller folder.
	exts := []string{"", ".js", ".ts", ".json"}
	dir := parentDir(callerFile)
	for {
		prefix := "_private/" + spec
		if dir != "" {
			prefix = dir + "/_private/" + spec
		}
		if cand, ok := safeRelPath(prefix); ok {
			for _, ext := range exts {
				try := cand + ext
				if _, exists := t.private[try]; exists {
					return rt.requireFile(try)
				}
			}
		}
		if dir == "" {
			break
		}
		dir = parentDir(dir)
	}

	// 2. pb_pages/node_modules
	if rel, ok := rt.resolveNodeModule(spec); ok {
		return rt.requireFile(rel)
	}

	// 3. fall back to the runtime's global require (hooks registry).
	globalReq := rt.vm.Get("require")
	if fn, ok := goja.AssertFunction(globalReq); ok {
		v, err := fn(goja.Undefined(), rt.vm.ToValue(spec))
		if err != nil {
			return nil, rt.toPageError(err)
		}
		return v, nil
	}
	return nil, newPageError(500, fmt.Sprintf("Cannot find module '%s'", spec), callerFile, 0)
}

func (rt *pageRuntime) requireFile(rel string) (goja.Value, error) {
	t := rt.state.table
	// Try extension candidates for files without extension.
	exts := []string{"", ".ts", ".js", ".json"}
	for _, ext := range exts {
		cand := rel + ext
		if pe, ok := t.private[cand]; ok {
			return rt.requirePrivateEntry(cand, pe)
		}
		if pe, ok := t.private[rel]; ok && ext == "" {
			return rt.requirePrivateEntry(rel, pe)
		}
		if ext != "" {
			if _, ok := safeRelPath(cand); !ok {
				continue
			}
			if fi, err := fs.Stat(t.fsys, cand); err == nil && !fi.IsDir() {
				return rt.requireLazyFile(cand)
			}
		} else if fi, err := fs.Stat(t.fsys, rel); err == nil && !fi.IsDir() {
			return rt.requireLazyFile(rel)
		}
	}
	return nil, newPageError(500, fmt.Sprintf("require: module not found: %s", rel), rt.currentFile, 0)
}

func (rt *pageRuntime) requirePrivateEntry(rel string, pe *privateEntry) (goja.Value, error) {
	switch pe.kind {
	case "code":
		return rt.getCodeModule(pe.code)
	case "json":
		return rt.parseJSONValue(pe.raw, rel)
	case "raw":
		return rt.vm.ToValue(string(pe.raw)), nil
	case "template":
		return nil, newPageError(500, fmt.Sprintf("require: %s is a template, not a module", rel), rel, 0)
	}
	return goja.Undefined(), nil
}

func (rt *pageRuntime) parseJSONValue(raw []byte, rel string) (goja.Value, error) {
	if len(raw) == 0 {
		return rt.vm.NewObject(), nil
	}
	parse := rt.vm.Get("JSON").ToObject(rt.vm).Get("parse")
	fn, ok := goja.AssertFunction(parse)
	if !ok {
		return nil, newPageError(500, "JSON.parse not available", rel, 0)
	}
	v, err := fn(goja.Undefined(), rt.vm.ToValue(string(raw)))
	if err != nil {
		return nil, rt.toPageError(err)
	}
	return v, nil
}

func (rt *pageRuntime) requireLazyFile(rel string) (goja.Value, error) {
	if pe, ok := rt.state.table.private[rel]; ok {
		return rt.requirePrivateEntry(rel, pe)
	}
	raw, err := fs.ReadFile(rt.state.table.fsys, rel)
	if err != nil {
		return nil, newPageError(500, fmt.Sprintf("require: %s: %v", rel, err), rel, 0)
	}
	ext := path.Ext(rel)
	if ext == ".json" {
		return rt.parseJSONValue(raw, rel)
	}
	if ext == ".ts" || ext == ".js" {
		code, err := rt.p.lazyCompile(rel, raw, ext == ".ts")
		if err != nil {
			return nil, err
		}
		return rt.getCodeModule(code)
	}
	return rt.vm.ToValue(string(raw)), nil
}

func (rt *pageRuntime) resolveNodeModule(spec string) (string, bool) {
	t := rt.state.table
	base := "node_modules/" + spec
	// package.json main
	pkgPath := base + "/package.json"
	if raw, err := fs.ReadFile(t.fsys, pkgPath); err == nil {
		var pkg struct {
			Main string `json:"main"`
		}
		if json.Unmarshal(raw, &pkg) == nil && pkg.Main != "" {
			main := path.Clean(base + "/" + pkg.Main)
			if rel, ok := safeRelPath(main); ok {
				for _, ext := range []string{"", ".js", ".ts", ".json", "/index.js", "/index.ts"} {
					cand := rel + ext
					if fi, err := fs.Stat(t.fsys, cand); err == nil && !fi.IsDir() {
						return cand, true
					}
				}
			}
		}
	}
	for _, cand := range []string{base + ".js", base + ".ts", base + ".json", base + "/index.js", base + "/index.ts", base + "/index.json"} {
		if rel, ok := safeRelPath(cand); ok {
			if fi, err := fs.Stat(t.fsys, rel); err == nil && !fi.IsDir() {
				return rel, true
			}
		}
	}
	return "", false
}

func (rt *pageRuntime) resolve(name, mode string) (goja.Value, error) {
	rel, ok := rt.lookupResolve(name)
	if !ok {
		return nil, newPageError(500, fmt.Sprintf("ctx.resolve: module not found: %s", name), rt.currentFile, 0)
	}
	pe := rt.state.table.private[rel]
	switch mode {
	case "require":
		if pe != nil {
			return rt.requirePrivateEntry(rel, pe)
		}
		return rt.requireLazyFile(rel)
	case "raw":
		raw, err := fs.ReadFile(rt.state.table.fsys, rel)
		if err != nil {
			return nil, newPageError(500, fmt.Sprintf("ctx.resolve: %s: %v", rel, err), rel, 0)
		}
		return rt.vm.ToValue(string(raw)), nil
	case "script":
		raw, err := fs.ReadFile(rt.state.table.fsys, rel)
		if err != nil {
			return nil, newPageError(500, fmt.Sprintf("ctx.resolve: %s: %v", rel, err), rel, 0)
		}
		return rt.vm.ToValue("<script>" + string(raw) + "</script>"), nil
	case "style":
		raw, err := fs.ReadFile(rt.state.table.fsys, rel)
		if err != nil {
			return nil, newPageError(500, fmt.Sprintf("ctx.resolve: %s: %v", rel, err), rel, 0)
		}
		return rt.vm.ToValue("<style>" + string(raw) + "</style>"), nil
	default:
		return nil, newPageError(500, fmt.Sprintf("ctx.resolve: unknown mode %q", mode), rel, 0)
	}
}

func (rt *pageRuntime) lookupResolve(name string) (string, bool) {
	t := rt.state.table
	exts := []string{"", ".js", ".ts", ".json"}
	find := func(prefix string) (string, bool) {
		cand, ok := safeRelPath(prefix)
		if !ok {
			return "", false
		}
		for _, ext := range exts {
			c := cand + ext
			if _, exists := t.private[c]; exists {
				return c, true
			}
		}
		return "", false
	}
	if strings.HasPrefix(name, "/") {
		rest := strings.TrimPrefix(name, "/")
		if !containsPrivateSegment(rest) {
			rest = "_private/" + rest
		}
		if !containsPrivateSegment(rest) {
			return "", false
		}
		return find(rest)
	}
	dir := rt.routeDir
	for {
		prefix := "_private/" + name
		if dir != "" {
			prefix = dir + "/_private/" + name
		}
		if rel, ok := find(prefix); ok {
			return rel, true
		}
		if dir == "" {
			break
		}
		dir = parentDir(dir)
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Runtime cache

type cachedValue struct {
	hash   string
	val    goja.Value
	module *goja.Object
}

type runtimeCache struct {
	mu      sync.Mutex
	entries map[string]cachedValue
	table   *routeTable
	gen     uint64
}

func newRuntimeCache() *runtimeCache {
	return &runtimeCache{entries: map[string]cachedValue{}}
}

func (c *runtimeCache) get(key, hash string) (goja.Value, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.entries[key]
	if !ok || v.hash != hash {
		return nil, false
	}
	if v.module != nil {
		if ex := v.module.Get("exports"); ex != nil && !goja.IsUndefined(ex) {
			return ex, true
		}
	}
	return v.val, true
}

func (c *runtimeCache) set(key, hash string, v goja.Value) {
	c.mu.Lock()
	c.entries[key] = cachedValue{hash: hash, val: v}
	c.mu.Unlock()
}

func (c *runtimeCache) setModule(key, hash string, module, exports *goja.Object) {
	c.mu.Lock()
	c.entries[key] = cachedValue{hash: hash, module: module, val: exports}
	c.mu.Unlock()
}

func (c *runtimeCache) del(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *runtimeCache) useTable(table *routeTable) *runtimeCache {
	c.mu.Lock()
	var gen uint64
	if table != nil {
		gen = table.gen
	}
	if c.table != table || c.gen != gen {
		c.table = table
		c.gen = gen
		// A cache from another table generation is dropped whole: an
		// unchanged module may hold exports captured from an old version of
		// a module it required.
		c.entries = map[string]cachedValue{}
	}
	c.mu.Unlock()
	return c
}

// runtimeCacheProperty is the single hidden property Pages installs on a
// runtime's global object. It is a non-writable, non-enumerable,
// non-configurable data property holding a Go-backed *runtimeCache object.
const runtimeCacheProperty = "__pagesRuntimeCache"

var mdPlaceholderSeq atomic.Uint64

// lookupRuntimeCache returns the per-runtime cache stored on vm, if any.
func lookupRuntimeCache(vm *goja.Runtime) *runtimeCache {
	if vm == nil {
		return nil
	}
	global := vm.GlobalObject()
	if global == nil {
		return nil
	}
	v := global.Get(runtimeCacheProperty)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	obj, ok := v.(*goja.Object)
	if !ok {
		return nil
	}
	c, _ := obj.Export().(*runtimeCache)
	return c
}

// getRuntimeCache returns the cache belonging to vm, creating and storing it on
// vm itself on first use. No Go-level map references runtimes or their cached
// goja values, so a discarded one-off runtime is collected with its cache.
func getRuntimeCache(vm *goja.Runtime) *runtimeCache {
	if c := lookupRuntimeCache(vm); c != nil {
		return c
	}
	c := newRuntimeCache()
	global := vm.GlobalObject()
	if global == nil {
		return c
	}
	if err := global.DefineDataProperty(
		runtimeCacheProperty,
		vm.ToValue(c),
		goja.FLAG_FALSE, // writable
		goja.FLAG_FALSE, // configurable
		goja.FLAG_FALSE, // enumerable
	); err != nil {
		// A hook already defined an incompatible property with our reserved
		// name; keep the cache request-scoped rather than leaking Go state.
		return c
	}
	return c
}

func (rt *pageRuntime) cache() *runtimeCache {
	return getRuntimeCache(rt.vm).useTable(rt.state.table)
}
