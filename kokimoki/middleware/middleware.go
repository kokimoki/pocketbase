// Package middleware provides routerUseBefore for PocketBase JSVM hook
// runtimes: global request middleware that runs its JS function on a pooled
// hook runtime, releases the runtime, and only then continues the request.
//
// A routerUse middleware runs e.next() inside the JS call, so the hook runtime
// stays busy for the whole request (for example a long-lived SSE connection).
// A routerUseBefore function cannot call e.next(); when it returns (and the
// response has not been written) Go calls e.Next() after the runtime has been
// returned to the pool.
package middleware

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
)

const (
	scriptName = "pb.js"

	nextNotAllowedMessage     = "routerUseBefore functions must not call e.next(); the request continues after the function returns"
	loaderOnlyMessage         = "routerUseBefore must be called while hooks load, not from a handler"
	interruptedMessage        = "routerUseBefore: request timed out"
	aroundNotCalledMessage    = "routerUseBefore: AroundRun did not run the Before function"
	promiseNotSupportedMsg    = "routerUseBefore: function returned a Promise/thenable; the Before function must be synchronous"
	iteratorNotSupportedMsg   = "routerUseBefore: function returned an iterator/generator object; the Before function must return normally"
	asyncNotSupportedMsg      = "routerUseBefore: async functions are not supported; the Before function must be synchronous"
	awaitNotSupportedMsg      = "routerUseBefore: await is not supported; the Before function must be synchronous"
	forAwaitNotSupportedMsg   = "routerUseBefore: for await is not supported; the Before function must be synchronous"
	generatorNotSupportedMsg  = "routerUseBefore: generator functions are not supported; the Before function must be a regular synchronous function"
	genericInternalErrorText  = "Something went wrong while processing your request."
	dataBoundMessageFormat    = `routerUseBefore: e.set(%q, …) stored a function/object bound to a JavaScript runtime; pass plain data`
	dataBoundMessageDetailFmt = `routerUseBefore: e.set(%q, …) stored a function/object bound to a JavaScript runtime (%s); pass plain data`
	dataBoundExtraFormat      = `routerUseBefore: e.event.extra[%q] stored a function/object bound to a JavaScript runtime; pass plain data`
	dataBoundExtraDetailFmt   = `routerUseBefore: e.event.extra[%q] stored a function/object bound to a JavaScript runtime (%s); pass plain data`
	dataBoundAuthFormat       = `routerUseBefore: e.auth stored a function/object bound to a JavaScript runtime; pass plain data`
	dataBoundAuthDetailFmt    = `routerUseBefore: e.auth stored a function/object bound to a JavaScript runtime (%s); pass plain data`

	gojaPackagePath       = "github.com/dop251/goja"
	lowestOnServePriority = -1 << 30
)

var errNextNotAllowed = errors.New(nextNotAllowedMessage)

// activeBefore tracks the Before function currently executing for a request.
// It is keyed by the real event pointer and is unreachable from JS.
var activeBefore sync.Map // map[*core.RequestEvent]*beforeRun

type panicFailure struct {
	detail string
}

func (e *panicFailure) Error() string {
	return "routerUseBefore: panic: " + e.detail
}

type beforeRun struct {
	running   atomic.Bool
	violation atomic.Bool
}

// Config controls the routerUseBefore middleware runner.
type Config struct {
	// AroundRun wraps every Before function execution on a borrowed runtime.
	// Optional. When set, the host owns execution deadlines: Config.Timeout
	// and the request-context cancellation watcher are ignored.
	AroundRun func(vm *goja.Runtime, run func() error) error

	// Timeout is the maximum execution time of one Before function when
	// AroundRun is nil (0 = no timeout). When it fires, the runtime is
	// interrupted; when the client disconnects, the request context
	// cancellation also interrupts the runtime. Ignored when AroundRun is set.
	Timeout time.Duration
}

// Middleware owns the routerUseBefore binding and runs Before functions on the
// JSVM hook executor pool. Register its OnInit and OnExecutors into the
// jsvm.Config used by the app.
type Middleware struct {
	app core.App
	cfg Config

	serving atomic.Bool

	runMu sync.RWMutex
	run   func(func(*goja.Runtime) error) error
}

// New creates a Middleware that registers routerUseBefore on hook runtimes and
// binds its functions as global router middleware when the app serves.
func New(app core.App, cfg Config) *Middleware {
	m := &Middleware{
		app: app,
		cfg: cfg,
	}
	if app != nil {
		// Mark serving as early as possible in the OnServe chain so a
		// routerUseBefore call from any serve hook/request handler is refused.
		app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
			Func: func(e *core.ServeEvent) error {
				m.serving.Store(true)
				return e.Next()
			},
			Priority: lowestOnServePriority,
		})
	}
	return m
}

// OnInit installs the routerUseBefore global on a JS runtime. Compose it into
// jsvm.Config.
func (m *Middleware) OnInit(vm *goja.Runtime) {
	vm.Set("routerUseBefore", func(call goja.FunctionCall) goja.Value {
		m.register(vm, call)
		return goja.Undefined()
	})
}

// OnExecutors receives the jsvm executor pool's run function. Compose it into
// jsvm.Config.
func (m *Middleware) OnExecutors(run func(func(*goja.Runtime) error) error) {
	m.runMu.Lock()
	m.run = run
	m.runMu.Unlock()
}

func (m *Middleware) getRun() func(func(*goja.Runtime) error) error {
	m.runMu.RLock()
	defer m.runMu.RUnlock()
	return m.run
}

// register compiles each function argument from its source at load time and
// registers a global router middleware for it. Registering through the app's
// OnServe hook keeps the order relative to routerUse (which also binds on
// OnServe) in registration order.
func (m *Middleware) register(vm *goja.Runtime, call goja.FunctionCall) {
	if m.serving.Load() || !isLoaderRuntime(vm) {
		panic(vm.NewTypeError(loaderOnlyMessage))
	}
	if m.app == nil {
		panic(vm.NewTypeError("routerUseBefore: the app is not configured"))
	}

	programs := make([]*goja.Program, 0, len(call.Arguments))
	for _, arg := range call.Arguments {
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			panic(vm.NewTypeError("routerUseBefore: middleware must be a function"))
		}
		if _, ok := goja.AssertFunction(arg); !ok {
			panic(vm.NewTypeError("routerUseBefore: middleware must be a function"))
		}

		source := arg.String()
		wrapped := "{(" + source + ").apply(undefined, __args)}"
		astProgram, parseErr := parser.ParseFile(nil, scriptName, wrapped, 0)
		if parseErr != nil {
			panic(vm.NewTypeError("routerUseBefore: invalid function: %v", parseErr))
		}
		if asyncMsg := findAsyncConstruct(astProgram); asyncMsg != "" {
			panic(vm.NewTypeError("%s", asyncMsg))
		}
		if exprProgram, exprErr := parser.ParseFile(nil, scriptName, "("+source+")", 0); exprErr == nil {
			if fn, ok := topLevelFunctionExpr(exprProgram).(*ast.FunctionLiteral); ok && fn.Generator {
				panic(vm.NewTypeError("%s", generatorNotSupportedMsg))
			}
		}
		pr, compileErr := goja.CompileAST(astProgram, true)
		if compileErr != nil {
			panic(vm.NewTypeError("routerUseBefore: invalid function: %v", compileErr))
		}
		programs = append(programs, pr)
	}

	if len(programs) == 0 {
		return
	}

	m.app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		for _, pr := range programs {
			pr := pr
			e.Router.BindFunc(func(re *core.RequestEvent) error {
				return m.handle(re, pr)
			})
			// The companion guard sits immediately after the Before handler.
			// If the Before function advances the real chain from JS (directly
			// or through an embedded field/Go handler), the guard sees the
			// active flag and stops the chain instead of running downstream.
			e.Router.BindFunc(m.guard)
		}
		return e.Next()
	})
}

func topLevelFunctionExpr(prg *ast.Program) ast.Expression {
	if prg == nil || len(prg.Body) != 1 {
		return nil
	}
	stmt, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil
	}
	return stmt.Expression
}

// isLoaderRuntime reports whether vm is the jsvm loader runtime. The loader is
// the only runtime that receives routerUse/routerAdd; executors and migration
// runtimes only get the shared binds.
func isLoaderRuntime(vm *goja.Runtime) bool {
	v := vm.Get("routerUse")
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return false
	}
	_, ok := goja.AssertFunction(v)
	return ok
}

// guard is the companion middleware after each Before function. While a Before
// function is running, any attempt to advance the real request chain through
// e.Next() lands here, records the violation and stops without calling Next.
func (m *Middleware) guard(e *core.RequestEvent) error {
	if value, ok := activeBefore.Load(e); ok {
		state := value.(*beforeRun)
		if state.running.Load() {
			state.violation.Store(true)
			return errNextNotAllowed
		}
	}
	return e.Next()
}

func (m *Middleware) handle(e *core.RequestEvent, pr *goja.Program) error {
	run := m.getRun()
	if run == nil {
		return errors.New("routerUseBefore: JavaScript executors are not ready yet")
	}

	state := &beforeRun{}
	state.running.Store(true)
	activeBefore.Store(e, state)

	var err error
	func() {
		defer func() {
			state.running.Store(false)
			activeBefore.Delete(e)
			if r := recover(); r != nil {
				err = &panicFailure{detail: fmt.Sprint(r)}
			}
		}()
		err = run(func(vm *goja.Runtime) (retErr error) {
			// Nothing may panic out of the callback passed to the executor
			// pool, where a panic would leave the pool item busy forever.
			defer func() {
				if r := recover(); r != nil {
					retErr = &panicFailure{detail: fmt.Sprint(r)}
				}
			}()

			return m.execOnVM(vm, e, pr)
		})
	}()

	if state.violation.Load() || errors.Is(err, errNextNotAllowed) {
		return exactAPIError(http.StatusInternalServerError, nextNotAllowedMessage)
	}
	var panicErr *panicFailure
	if errors.As(err, &panicErr) {
		if m.app != nil && m.app.Logger() != nil {
			m.app.Logger().Error("[routerUseBefore] panic in Before function", slog.String("panic", panicErr.detail))
		}
		return router.NewInternalServerError(genericInternalErrorText, panicErr)
	}
	if err != nil {
		var interrupted *goja.InterruptedError
		if errors.As(err, &interrupted) {
			return exactAPIError(http.StatusServiceUnavailable, interruptedMessage)
		}
		return err
	}

	// A Before function may abort by writing the response itself (e.json,
	// e.redirect, ...). The runtime has already been released at this point;
	// stop the chain without advancing.
	if e.Written() {
		return nil
	}

	return e.Next()
}

func (m *Middleware) execOnVM(vm *goja.Runtime, e *core.RequestEvent, pr *goja.Program) error {
	stop := func() {}
	if m.cfg.AroundRun == nil {
		stop = m.armDeadline(vm, e)
	}
	defer func() {
		stop()
		vm.ClearInterrupt()
	}()

	vm.ClearInterrupt()

	if m.cfg.AroundRun != nil {
		return m.runWithAround(vm, e, pr)
	}
	return m.callAndValidate(vm, e, pr)
}

func (m *Middleware) runWithAround(vm *goja.Runtime, e *core.RequestEvent, pr *goja.Program) error {
	called := false
	var callErr error
	call := func() error {
		if called {
			return errors.New("routerUseBefore: AroundRun called run more than once")
		}
		called = true
		callErr = m.callAndValidate(vm, e, pr)
		return callErr
	}

	aerr := callAround(m.cfg.AroundRun, vm, call)
	if !called {
		if aerr != nil {
			return m.foreignAroundError(aerr)
		}
		return exactAPIError(http.StatusInternalServerError, aroundNotCalledMessage)
	}
	if aerr != nil {
		if callErr != nil && errors.Is(aerr, callErr) {
			return callErr
		}
		return m.foreignAroundError(aerr)
	}
	return callErr
}

func (m *Middleware) foreignAroundError(err error) error {
	if m.app != nil && m.app.Logger() != nil {
		m.app.Logger().Error("[routerUseBefore] AroundRun failed", slog.String("error", err.Error()))
	}
	// The foreign error stays in RawData and the log; the client only sees the
	// generic internal message.
	return router.NewInternalServerError(genericInternalErrorText, err)
}

func (m *Middleware) callAndValidate(vm *goja.Runtime, e *core.RequestEvent, pr *goja.Program) error {
	before := snapshotBeforeState(e)
	callErr := m.callBefore(vm, e, pr)
	if dataErr := validateBeforeState(e, before); dataErr != nil {
		return dataErr
	}
	return callErr
}

func (m *Middleware) callBefore(vm *goja.Runtime, e *core.RequestEvent, pr *goja.Program) error {
	oldApp := vm.Get("$app")
	vm.Set("$app", e.App)
	vm.Set("__args", []any{e})
	defer func() {
		vm.Set("__args", goja.Undefined())
		vm.Set("$app", oldApp)
	}()

	res, err := vm.RunProgram(pr)
	if err != nil {
		return normalizeException(err)
	}

	if isThenable(res) {
		return exactAPIError(http.StatusInternalServerError, promiseNotSupportedMsg)
	}
	if isIterator(vm, res) {
		return exactAPIError(http.StatusInternalServerError, iteratorNotSupportedMsg)
	}

	// check for returned Go error value
	if resErr := checkGojaValueForError(res); resErr != nil {
		return resErr
	}

	return nil
}

type snapshotEntry struct {
	value any
	bound bool
}

type mapSnapshot map[string]snapshotEntry

type requestSnapshot struct {
	store mapSnapshot
	extra mapSnapshot
	auth  *authSnapshot
}

type authSnapshot struct {
	rec    *core.Record
	custom mapSnapshot
	fields mapSnapshot
	expand mapSnapshot
}

func snapshotBeforeState(e *core.RequestEvent) *requestSnapshot {
	return &requestSnapshot{
		store: snapshotMap(e.GetAll()),
		extra: snapshotMap(e.Extra),
		auth:  snapshotAuth(e.Auth),
	}
}

func snapshotMap(m map[string]any) mapSnapshot {
	out := make(mapSnapshot, len(m))
	for k, v := range m {
		out[k] = snapshotEntry{value: v, bound: runtimeValueBound(v)}
	}
	return out
}

func runtimeValueBound(v any) bool {
	if v == nil {
		return false
	}
	return walkRuntimeBound(reflect.ValueOf(v), make(map[valueVisitKey]bool), 0).any()
}

func snapshotAuth(rec *core.Record) *authSnapshot {
	if rec == nil {
		return &authSnapshot{}
	}
	return &authSnapshot{
		rec:    rec,
		custom: snapshotMap(recordCustomData(rec)),
		fields: snapshotMap(recordFieldsData(rec)),
		expand: snapshotMap(recordExpandData(rec)),
	}
}

// validateBeforeState checks values a Before function added or mutated in the
// event store, hook.Event.Extra and e.Auth. Any value holding a runtime-bound
// object or func that was not already bound before the call is cleared where
// possible and fails the request, since the runtime is about to be released
// and the value may be read by another runtime later.
func validateBeforeState(e *core.RequestEvent, before *requestSnapshot) error {
	storeErr := validateStore(e, before.store)
	extraErr := validateExtra(e, before.extra)
	authErr := validateAuth(e.Auth, before.auth, authDataError)
	// Keep cleaning all locations, but report the first failure.
	for _, err := range []error{storeErr, extraErr, authErr} {
		if err != nil {
			return err
		}
	}
	return nil
}

type badMapEntry struct {
	key    string
	detail string
}

// checkMapSnapshot applies the before/after rule for one string-keyed map.
// Only an unchanged func is skipped by identity. For every other pre-existing
// value, an already-bound value is left alone (R3); otherwise the current value
// is walked and rejected when it became bound (new key, replaced value, or an
// in-place mutation of a pre-existing container).
func checkMapSnapshot(after map[string]any, before mapSnapshot, remove func(key string)) []badMapEntry {
	var bad []badMapEntry
	for key, val := range after {
		if entry, existed := before[key]; existed {
			if isFuncValue(entry.value) && sameIdentity(entry.value, val) {
				continue
			}
			if !isFuncValue(entry.value) && entry.bound {
				continue
			}
		}
		if hasBad, detail := runtimeBoundDetail(val); hasBad {
			if remove != nil {
				remove(key)
			}
			bad = append(bad, badMapEntry{key: key, detail: detail})
		}
	}
	sort.Slice(bad, func(i, j int) bool { return bad[i].key < bad[j].key })
	return bad
}

func isFuncValue(v any) bool {
	return v != nil && reflect.TypeOf(v).Kind() == reflect.Func
}

func dataBoundSubjectError(subject, detail string) *router.ApiError {
	msg := fmt.Sprintf(`routerUseBefore: %s stored a function/object bound to a JavaScript runtime`, subject)
	if detail != "" {
		msg += " (" + detail + ")"
	}
	msg += "; pass plain data"
	return exactAPIError(http.StatusInternalServerError, msg)
}

func storeDataError(entry badMapEntry) *router.ApiError {
	return dataBoundSubjectError(fmt.Sprintf(`e.set(%q, …)`, entry.key), entry.detail)
}

func validateStore(e *core.RequestEvent, before mapSnapshot) error {
	bad := checkMapSnapshot(e.GetAll(), before, func(key string) {
		e.Set(key, nil)
	})
	if len(bad) == 0 {
		return nil
	}
	return storeDataError(bad[0])
}

func validateExtra(e *core.RequestEvent, before mapSnapshot) error {
	bad := checkMapSnapshot(e.Extra, before, func(key string) {
		delete(e.Extra, key)
	})
	if len(bad) == 0 {
		return nil
	}
	return dataBoundSubjectError(fmt.Sprintf(`e.event.extra[%q]`, bad[0].key), bad[0].detail)
}

func authDataError(detail string) *router.ApiError {
	return dataBoundSubjectError("e.auth", detail)
}

func validateAuth(cur *core.Record, before *authSnapshot, errorFn func(detail string) *router.ApiError) error {
	if before == nil {
		before = &authSnapshot{}
	}
	if before.rec == nil && cur == nil {
		return nil
	}
	if before.rec == cur {
		if cur == nil {
			return nil
		}
		return validateRecordMaps(cur, before, false, errorFn)
	}
	if cur == nil {
		return nil
	}
	return validateRecordMaps(cur, &authSnapshot{}, true, errorFn)
}

func validateRecordMaps(rec *core.Record, before *authSnapshot, whole bool, errorFn func(detail string) *router.ApiError) error {
	check := func(label string, after map[string]any, beforeSnap mapSnapshot, clear func(*core.Record, string)) error {
		beforeMap := beforeSnap
		if whole {
			beforeMap = nil
		}
		bad := checkMapSnapshot(after, beforeMap, func(key string) { clear(rec, key) })
		if len(bad) == 0 {
			return nil
		}
		detail := fmt.Sprintf(`%s %q`, label, bad[0].key)
		if bad[0].detail != "" {
			detail += " (" + bad[0].detail + ")"
		}
		return errorFn(detail)
	}
	if err := check("record field", recordCustomData(rec), before.custom, clearRecordKey); err != nil {
		return err
	}
	if err := check("record field", recordFieldsData(rec), before.fields, clearRecordKey); err != nil {
		return err
	}
	return check("record expand", recordExpandData(rec), before.expand, clearRecordExpandKey)
}

func runtimeBoundDetail(v any) (bool, string) {
	if v == nil {
		return false, ""
	}
	result := walkRuntimeBound(reflect.ValueOf(v), make(map[valueVisitKey]bool), 0)
	if !result.any() {
		return false, ""
	}
	if result.tooDeep {
		return true, "too deeply nested to verify"
	}
	if rec, ok := v.(*core.Record); ok {
		if key := firstBadRecordField(rec); key != "" {
			return true, fmt.Sprintf(`record field %q`, key)
		}
	}
	return true, ""
}

func firstBadRecordField(rec *core.Record) string {
	sections := []map[string]any{
		recordCustomData(rec),
		recordFieldsData(rec),
		recordExpandData(rec),
	}
	for _, data := range sections {
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if walkRuntimeBound(reflect.ValueOf(data[key]), make(map[valueVisitKey]bool), 0).any() {
				return key
			}
		}
	}
	return ""
}

func recordCustomData(r *core.Record) (m map[string]any) {
	if r == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			m = nil
		}
	}()
	if r.Collection() == nil {
		return nil
	}
	return r.CustomData()
}

func recordFieldsData(r *core.Record) (m map[string]any) {
	if r == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			m = nil
		}
	}()
	if r.Collection() == nil {
		return nil
	}
	return r.FieldsData()
}

func recordExpandData(r *core.Record) (m map[string]any) {
	if r == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			m = nil
		}
	}()
	return r.Expand()
}

func clearRecordKey(r *core.Record, key string) {
	if r == nil {
		return
	}
	defer func() { _ = recover() }()
	r.SetRaw(key, nil)
}

func clearRecordExpandKey(r *core.Record, key string) {
	if r == nil {
		return
	}
	defer func() { _ = recover() }()
	exp := r.Expand()
	delete(exp, key)
	r.SetExpand(exp)
}

// sameIdentity checks whether a value is unchanged from its pre-call snapshot
// by identity: comparable ==, funcs by pointer, maps/slices by header pointer.
func sameIdentity(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Comparable() {
		return a == b
	}
	switch va.Kind() {
	case reflect.Func:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer()
	case reflect.Map:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer()
	case reflect.Slice:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer() && va.Len() == vb.Len()
	case reflect.Ptr, reflect.Chan, reflect.UnsafePointer:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer()
	}
	return false
}

type valueVisitKey struct {
	typ reflect.Type
	ptr uintptr
	len int
}

const maxWalkDepth = 64

type boundWalkResult struct {
	bound   bool
	tooDeep bool
}

func (r boundWalkResult) any() bool {
	return r.bound || r.tooDeep
}

func isGojaBoundType(t reflect.Type) bool {
	if t == nil {
		return false
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.PkgPath() == gojaPackagePath
}

func walkRuntimeBound(v reflect.Value, seen map[valueVisitKey]bool, depth int) boundWalkResult {
	if !v.IsValid() {
		return boundWalkResult{}
	}
	if depth > maxWalkDepth {
		return boundWalkResult{bound: true, tooDeep: true}
	}
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return boundWalkResult{}
		}
		return walkRuntimeBound(v.Elem(), seen, depth+1)
	}
	t := v.Type()
	if t.Kind() == reflect.Func {
		if v.IsNil() {
			return boundWalkResult{}
		}
		return boundWalkResult{bound: true}
	}
	if isGojaBoundType(t) {
		return boundWalkResult{bound: true}
	}
	if t == reflect.TypeOf(time.Time{}) {
		return boundWalkResult{}
	}

	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return boundWalkResult{}
		}
		key := valueVisitKey{typ: t, ptr: v.Pointer()}
		if seen[key] {
			return boundWalkResult{}
		}
		seen[key] = true
		if v.CanInterface() {
			if rec, ok := v.Interface().(*core.Record); ok {
				for _, data := range []map[string]any{recordCustomData(rec), recordFieldsData(rec), recordExpandData(rec)} {
					for _, val := range data {
						if res := walkRuntimeBound(reflect.ValueOf(val), seen, depth+1); res.any() {
							return res
						}
					}
				}
				return boundWalkResult{}
			}
		}
		return walkRuntimeBound(v.Elem(), seen, depth+1)
	case reflect.Map:
		if v.IsNil() {
			return boundWalkResult{}
		}
		key := valueVisitKey{typ: t, ptr: v.Pointer()}
		if seen[key] {
			return boundWalkResult{}
		}
		seen[key] = true
		iter := v.MapRange()
		for iter.Next() {
			if res := walkRuntimeBound(iter.Key(), seen, depth+1); res.any() {
				return res
			}
			if res := walkRuntimeBound(iter.Value(), seen, depth+1); res.any() {
				return res
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return boundWalkResult{}
		}
		key := valueVisitKey{typ: t, ptr: v.Pointer(), len: v.Len()}
		if seen[key] {
			return boundWalkResult{}
		}
		seen[key] = true
		for i := 0; i < v.Len(); i++ {
			if res := walkRuntimeBound(v.Index(i), seen, depth+1); res.any() {
				return res
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if res := walkRuntimeBound(v.Index(i), seen, depth+1); res.any() {
				return res
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if !f.CanInterface() {
				continue
			}
			if res := walkRuntimeBound(f, seen, depth+1); res.any() {
				return res
			}
		}
	}

	return boundWalkResult{}
}

// findAsyncConstruct walks the program AST for async functions/arrows, await
// expressions and for-await loops, like pages' sync-only check.
func findAsyncConstruct(prg *ast.Program) string {
	if prg == nil {
		return ""
	}
	visited := map[uintptr]bool{}
	found := ""
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		if found != "" || !v.IsValid() {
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
					found = awaitNotSupportedMsg
					return
				case *ast.FunctionLiteral:
					if n.Async {
						found = asyncNotSupportedMsg
						return
					}
				case *ast.ArrowFunctionLiteral:
					if n.Async {
						found = asyncNotSupportedMsg
						return
					}
				case *ast.ForOfStatement:
					if n.Await {
						found = forAwaitNotSupportedMsg
						return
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
	visit(reflect.ValueOf(prg.Body))
	return found
}

// armDeadline interrupts vm on Config.Timeout or request-context cancellation
// when the host has not supplied AroundRun. Callbacks are serialized with stop
// so no Interrupt can run after run() returns and the runtime is cleared.
func (m *Middleware) armDeadline(vm *goja.Runtime, e *core.RequestEvent) func() {
	timeout := m.cfg.Timeout
	var reqCtx context.Context
	if e != nil && e.Request != nil {
		reqCtx = e.Request.Context()
	}
	if timeout <= 0 && (reqCtx == nil || reqCtx.Done() == nil) {
		return func() {}
	}

	var mu sync.Mutex
	stopped := false
	interrupt := func(reason string) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		vm.Interrupt(reason)
	}

	var stopTimer func() bool
	if timeout > 0 {
		timer := time.AfterFunc(timeout, func() { interrupt("routerUseBefore: request timeout") })
		stopTimer = timer.Stop
	}
	var stopCtx func() bool
	if reqCtx != nil && reqCtx.Done() != nil {
		stopCtx = context.AfterFunc(reqCtx, func() { interrupt("routerUseBefore: request cancelled") })
	}

	return func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		stopped = true
		mu.Unlock()
		if stopTimer != nil {
			stopTimer()
		}
		if stopCtx != nil {
			stopCtx()
		}
	}
}

func callAround(mw func(*goja.Runtime, func() error) error, vm *goja.Runtime, call func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("routerUseBefore: AroundRun panic: %v", r)
		}
	}()
	return mw(vm, call)
}

// exactAPIError builds an ApiError keeping message verbatim (NewApiError's
// Sentenize would change its capitalization/punctuation).
func exactAPIError(status int, message string) *router.ApiError {
	apiErr := router.NewApiError(status, message, nil)
	// Deliberate second assignment: preserve the documented exact message.
	apiErr.Message = message
	return apiErr
}

// checkGojaValueForError resolves the provided goja.Value and tries to extract
// its underlying error value (if any).
func checkGojaValueForError(value goja.Value) error {
	if value == nil {
		return nil
	}

	if err, ok := value.Export().(error); ok {
		return err
	}
	return nil
}

func isThenable(v goja.Value) (thenable bool) {
	if v == nil || goja.IsNull(v) || goja.IsUndefined(v) {
		return false
	}
	obj, ok := v.(*goja.Object)
	if !ok {
		return false
	}
	defer func() {
		if recover() != nil {
			// A throwing then getter must not let the chain continue either.
			thenable = true
		}
	}()
	then := obj.Get("then")
	if then == nil || goja.IsUndefined(then) || goja.IsNull(then) {
		return false
	}
	_, ok = goja.AssertFunction(then)
	return ok
}

var iteratorCheckProgram = goja.MustCompile(scriptName, `{((v) => {
	if (v === null || v === undefined) return false;
	if (typeof v !== "object" && typeof v !== "function") return false;
	try {
		if (typeof v[Symbol.iterator] !== "function") return false;
		if (typeof v.next !== "function") return false;
		if (Array.isArray(v)) return false;
		if (v instanceof String) return false;
		if (v instanceof Map) return false;
		if (v instanceof Set) return false;
		if (typeof ArrayBuffer === "function" && ArrayBuffer.isView && ArrayBuffer.isView(v)) return false;
		return true;
	} catch (e) {
		return false;
	}
})(__args[0])}`, true)

func isIterator(vm *goja.Runtime, v goja.Value) (iterator bool) {
	if v == nil || goja.IsNull(v) || goja.IsUndefined(v) {
		return false
	}
	obj, ok := v.(*goja.Object)
	if !ok {
		return false
	}
	defer func() {
		if recover() != nil {
			iterator = true
		}
	}()
	// Exempt Go-wrapped host objects such as the request event itself: their
	// ExportType is the original Go type, not a JS object's map/slice.
	et := obj.ExportType()
	if et == nil || (et.Kind() != reflect.Map && et.Kind() != reflect.Slice) {
		return false
	}
	oldArgs := vm.Get("__args")
	defer vm.Set("__args", oldArgs)
	vm.Set("__args", []any{v})
	res, err := vm.RunProgram(iteratorCheckProgram)
	if err != nil || res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return false
	}
	return res.ToBoolean()
}

// normalizeException checks if the provided error is a goja.Exception and
// attempts to return its underlying Go error.
func normalizeException(err error) error {
	if err == nil {
		return nil
	}

	jsException, ok := err.(*goja.Exception)
	if !ok {
		return err
	}

	switch v := jsException.Value().Export().(type) {
	case error:
		err = v
	case map[string]any: // goja.GoError
		if vErr, ok := v["value"].(error); ok {
			err = vErr
		}
	}

	return err
}
