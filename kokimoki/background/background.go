// Package background provides $background.run for PocketBase JSVM hook
// runtimes: it accepts work that outlives the hook that started it.
//
// Accepted calls run on the executor runtime pool, at most MaxConcurrent at
// once. Calls over the cap wait in a bounded in-memory FIFO queue (MaxQueued)
// and start when a slot frees; only a full queue refuses the call. Waiting
// calls hold only their compiled program and serialised JSON data, and are as
// non-durable as running ones: a restart or shutdown drops them (running calls
// are interrupted, waiting calls are logged and dropped without starting).
//
// MaxLifetime bounds the time a single call runs on a runtime, measured from
// when it starts. It does not bound a chain of calls: a function that
// re-submits itself can keep a host Gate busy, and the host's Gate is what can
// refuse such a chain. An interrupt does not stop a blocking Go binding (for
// example sleep or $http.send): the slot is held until the native call
// returns.
//
// Gate observes acceptance and completion of both running and waiting calls.
// Running reports calls on a runtime and Waiting reports queued calls.
package background

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
)

const (
	defaultMaxConcurrent  = 4
	defaultMaxLifetime    = 15 * time.Minute
	defaultMaxDataBytes   = 256 * 1024
	defaultMaxSourceBytes = 256 * 1024

	maxLabelBytes       = 120
	maxLoggedErrorBytes = 2048

	// scriptName is the name given to compiled background programs so goja
	// stack traces look like PocketBase's own handler programs.
	scriptName = "pb.js"

	shutdownMessage = "background call interrupted: the app is shutting down"
	shutdownError   = "the app is shutting down"

	fallbackErrorText = "error text unavailable (the thrown value could not be converted to text)"

	asyncNotSupportedMessage = "$background.run: fn must be a synchronous function (async functions and promises are not supported)"
	promiseResultMessage     = "background call returned a Promise; its result is ignored and nothing waits for it"
)

// Config controls the background runtime.
type Config struct {
	// MaxConcurrent is the maximum number of background calls running on a
	// runtime at once. Zero or a negative value means defaultMaxConcurrent.
	MaxConcurrent int

	// MaxQueued is the maximum number of accepted calls that may wait in the
	// FIFO queue for a free concurrency slot. Zero or a negative value means
	// no queue: a call over the concurrency cap is refused.
	MaxQueued int

	// MaxLifetime is the maximum running time of a background call, measured
	// from when it starts on a runtime, before it is interrupted. Zero or a
	// negative value means defaultMaxLifetime.
	MaxLifetime time.Duration

	// MaxDataBytes caps the serialised JSON size of the data argument. Zero or
	// a negative value means defaultMaxDataBytes (256 KiB).
	MaxDataBytes int

	// MaxSourceBytes caps the size of the function source text accepted by
	// $background.run. Zero or a negative value means defaultMaxSourceBytes
	// (256 KiB).
	MaxSourceBytes int

	// Gate lets a host observe and veto accepted calls: it is called when a
	// call is accepted (before it starts or waits) and returns a function to
	// call when the call ends on any path, or an error to refuse acceptance
	// (the error message is thrown to the JS caller). It is optional.
	Gate func() (done func(), err error)
}

type runtimeIntrinsics struct {
	functionToString goja.Callable
	jsonStringify    goja.Callable
}

// runtimeIntrinsicsProperty is the single hidden property Background installs
// on a runtime's global object. It is a non-writable, non-enumerable,
// non-configurable data property holding a frozen object with two
// non-writable, non-enumerable, non-configurable data properties:
// "fnToString" (the original Function.prototype.toString) and
// "jsonStringify" (the original JSON.stringify). The state lives on the
// runtime itself, so one-off runtimes discarded by the jsvm pool are
// collected with their intrinsics and no Go-side map retains them.
const (
	runtimeIntrinsicsProperty          = "__backgroundRuntime"
	intrinsicsFunctionToStringProperty = "fnToString"
	intrinsicsJSONStringifyProperty    = "jsonStringify"
)

// Background owns the $background API and the lifetime/concurrency state for
// all runtimes that use it.
type Background struct {
	app core.App
	cfg Config

	// acceptMu serialises acceptance so capacity checks and FIFO order stay
	// consistent across Gate calls (b.mu is not held while Gate runs).
	acceptMu sync.Mutex

	mu             sync.Mutex
	run            func(call func(vm *goja.Runtime) error) error
	running        int
	queue          []*task
	terminated     bool
	restartPending bool
	active         map[*activeCall]struct{}

	// afterAttachForTest is an unexported seam used by tests to force an
	// ordering between attaching a runtime to a call and running on it.
	afterAttachForTest func()
}

// New creates a Background and wires its shutdown into the app's terminate
// hook. Register the returned value's OnInit and OnExecutors into the
// jsvm.Config used by the app.
func New(app core.App, cfg Config) *Background {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultMaxConcurrent
	}
	if cfg.MaxQueued < 0 {
		cfg.MaxQueued = 0
	}
	if cfg.MaxLifetime <= 0 {
		cfg.MaxLifetime = defaultMaxLifetime
	}
	if cfg.MaxDataBytes <= 0 {
		cfg.MaxDataBytes = defaultMaxDataBytes
	}
	if cfg.MaxSourceBytes <= 0 {
		cfg.MaxSourceBytes = defaultMaxSourceBytes
	}

	b := &Background{
		app:    app,
		cfg:    cfg,
		active: map[*activeCall]struct{}{},
	}

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		b.onTerminate(e.IsRestart)
		return e.Next()
	})
	app.OnBootstrap().BindFunc(func(e *core.BootstrapEvent) error {
		// A failed app.Restart() re-bootstraps the app after the restart
		// terminate event; accept calls again if the app is still alive.
		b.rearmAfterRestart()
		return e.Next()
	})

	return b
}

// OnInit installs $background on a JS runtime. Compose it into jsvm.Config.
func (b *Background) OnInit(vm *goja.Runtime) {
	// Capture the originals before any tenant code runs and keep them on the
	// runtime itself (never in a Go-side map that would retain one-off
	// runtimes).
	_ = installRuntimeIntrinsics(vm)

	api := vm.NewObject()
	api.Set("run", func(call goja.FunctionCall) goja.Value {
		b.runFromJS(vm, call)
		return goja.Undefined()
	})
	vm.Set("$background", api)
}

// installRuntimeIntrinsics records the runtime's original
// Function.prototype.toString and JSON.stringify on the runtime's global
// object as a non-writable, non-configurable, non-enumerable data property
// whose value is a frozen object with two similarly immutable data properties.
// Tenant code can read it but cannot replace, delete, redefine or extend it.
func installRuntimeIntrinsics(vm *goja.Runtime) error {
	global := vm.GlobalObject()
	if global == nil {
		return errors.New("no global object")
	}

	fnCtor, ok := vm.Get("Function").(*goja.Object)
	if !ok {
		return errors.New("Function is not available")
	}
	fnProto, ok := fnCtor.Get("prototype").(*goja.Object)
	if !ok {
		return errors.New("Function.prototype is not available")
	}
	fnToString := fnProto.Get("toString")
	if _, ok := goja.AssertFunction(fnToString); !ok {
		return errors.New("Function.prototype.toString is not callable")
	}

	jsonObj, ok := vm.Get("JSON").(*goja.Object)
	if !ok {
		return errors.New("JSON is not available")
	}
	jsonStringify := jsonObj.Get("stringify")
	if _, ok := goja.AssertFunction(jsonStringify); !ok {
		return errors.New("JSON.stringify is not callable")
	}

	holder := vm.NewObject()
	if err := holder.DefineDataProperty(
		intrinsicsFunctionToStringProperty,
		fnToString,
		goja.FLAG_FALSE, // writable
		goja.FLAG_FALSE, // configurable
		goja.FLAG_FALSE, // enumerable
	); err != nil {
		return err
	}
	if err := holder.DefineDataProperty(
		intrinsicsJSONStringifyProperty,
		jsonStringify,
		goja.FLAG_FALSE, // writable
		goja.FLAG_FALSE, // configurable
		goja.FLAG_FALSE, // enumerable
	); err != nil {
		return err
	}

	objectCtor, ok := vm.Get("Object").(*goja.Object)
	if !ok {
		return errors.New("Object is not available")
	}
	freeze, ok := goja.AssertFunction(objectCtor.Get("freeze"))
	if !ok {
		return errors.New("Object.freeze is not callable")
	}
	if _, err := freeze(goja.Undefined(), holder); err != nil {
		return err
	}

	return global.DefineDataProperty(
		runtimeIntrinsicsProperty,
		holder,
		goja.FLAG_FALSE, // writable
		goja.FLAG_FALSE, // configurable
		goja.FLAG_FALSE, // enumerable
	)
}

func lookupIntrinsics(vm *goja.Runtime) (runtimeIntrinsics, error) {
	var intr runtimeIntrinsics
	if vm == nil {
		return intr, errors.New("runtime intrinsics are not initialized")
	}
	global := vm.GlobalObject()
	if global == nil {
		return intr, errors.New("runtime intrinsics are not initialized")
	}
	holder, ok := global.Get(runtimeIntrinsicsProperty).(*goja.Object)
	if !ok || holder == nil {
		return intr, errors.New("runtime intrinsics are not initialized")
	}
	fn, ok := goja.AssertFunction(holder.Get(intrinsicsFunctionToStringProperty))
	if !ok {
		return intr, errors.New("runtime intrinsics are not initialized")
	}
	stringify, ok := goja.AssertFunction(holder.Get(intrinsicsJSONStringifyProperty))
	if !ok {
		return intr, errors.New("runtime intrinsics are not initialized")
	}
	intr.functionToString = fn
	intr.jsonStringify = stringify
	return intr, nil
}

// OnExecutors receives the executor pool's run function. Compose it into
// jsvm.Config.
func (b *Background) OnExecutors(run func(call func(vm *goja.Runtime) error) error) {
	b.mu.Lock()
	b.run = run
	b.mu.Unlock()
}

// Running returns the number of background calls that are currently running
// on an executor runtime.
func (b *Background) Running() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// Waiting returns the number of accepted background calls that are waiting in
// the FIFO queue for a free concurrency slot.
func (b *Background) Waiting() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.queue)
}

// runFromJS validates and serialises the call in the calling runtime, then
// starts it or appends it to the waiting queue. Validation and JSON.stringify
// happen here in the caller so failures are catchable by the calling hook.
func (b *Background) runFromJS(vm *goja.Runtime, call goja.FunctionCall) {
	fnArg := call.Argument(0)
	if goja.IsUndefined(fnArg) || goja.IsNull(fnArg) {
		throwJS(vm, "$background.run: fn must be a function")
	}
	if _, ok := goja.AssertFunction(fnArg); !ok {
		throwJS(vm, "$background.run: fn must be a function")
	}

	// Take the source from the intrinsic Function.prototype.toString captured
	// at OnInit, not fnArg.String(): the latter honours an own toString
	// property owned by tenant code and could inject top-level statements into
	// the compiled program.
	source, sourceErr := b.functionSource(vm, fnArg)
	if sourceErr != nil {
		throwJS(vm, "$background.run: "+sourceErr.Error())
	}
	if len(source) > b.cfg.MaxSourceBytes {
		throwJS(vm, fmt.Sprintf(
			"$background.run: function source is too large (%d bytes; limit is %d bytes)",
			len(source), b.cfg.MaxSourceBytes,
		))
	}
	// Verify the source is exactly one function expression before compiling
	// it; tenant code cannot smuggle extra statements or an async/generator
	// function through the source text.
	wrapped := "(" + source + ")"
	astProgram, parseErr := parser.ParseFile(nil, scriptName, wrapped, 0)
	if parseErr != nil {
		if strings.Contains(source, "[native code]") {
			throwJS(vm, "$background.run: fn must be a JavaScript function (native and bound functions are not supported)")
		}
		throwJS(vm, "$background.run: invalid function source: "+errorText(parseErr))
	}
	if validateErr := validateBackgroundFunction(astProgram); validateErr != nil {
		throwJS(vm, validateErr.Error())
	}
	program, compileErr := goja.CompileAST(astProgram, true)
	if compileErr != nil {
		throwJS(vm, "$background.run: invalid function source: "+errorText(compileErr))
	}

	task := &task{
		label:   functionLabel(source),
		program: program,
	}

	// data is optional; an explicit undefined is the same as omitting it.
	if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) {
		raw, serErr := b.serializeData(vm, call.Argument(1))
		if serErr != nil {
			throwJS(vm, serErr.Error())
		}
		task.dataJSON = raw
		task.hasData = true
	}

	b.acceptMu.Lock()
	defer b.acceptMu.Unlock()

	// Check capacity before calling the host gate so a full app rejects
	// immediately without observing the gate.
	b.mu.Lock()
	if b.terminated {
		b.mu.Unlock()
		throwJS(vm, shutdownError)
	}
	if b.run == nil {
		b.mu.Unlock()
		throwJS(vm, "$background.run: background executors are not ready yet")
	}
	if b.running >= b.cfg.MaxConcurrent && len(b.queue) >= b.cfg.MaxQueued {
		running := b.running
		waiting := len(b.queue)
		maxQueued := b.cfg.MaxQueued
		b.mu.Unlock()
		throwJS(vm, capacityMessage(running, waiting, maxQueued))
	}
	b.mu.Unlock()

	if b.cfg.Gate != nil {
		done, gateErr := callGate(b.cfg.Gate)
		if gateErr != nil {
			throwJS(vm, errorText(gateErr))
		}
		task.gateDone = done
	}

	b.mu.Lock()
	if b.terminated {
		b.mu.Unlock()
		b.redeemGate(task)
		throwJS(vm, shutdownError)
	}
	if b.running < b.cfg.MaxConcurrent && len(b.queue) == 0 {
		active := &activeCall{}
		b.active[active] = struct{}{}
		b.running++
		run := b.run
		b.mu.Unlock()
		go b.execute(task, active, run)
		return
	}
	if len(b.queue) < b.cfg.MaxQueued {
		b.queue = append(b.queue, task)
		b.mu.Unlock()
		return
	}
	// acceptMu and the finisher's slot handoff make this unreachable, but
	// keep the refusal consistent if capacity ever disappears here.
	running := b.running
	waiting := len(b.queue)
	maxQueued := b.cfg.MaxQueued
	b.mu.Unlock()
	b.redeemGate(task)
	throwJS(vm, capacityMessage(running, waiting, maxQueued))
}

func validateBackgroundFunction(prg *ast.Program) error {
	if prg == nil || len(prg.Body) != 1 {
		return errors.New("$background.run: fn must be a function")
	}
	stmt, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return errors.New("$background.run: fn must be a function")
	}
	var node ast.Node
	var async, generator bool
	switch fn := stmt.Expression.(type) {
	case *ast.FunctionLiteral:
		node = fn
		async = fn.Async
		generator = fn.Generator
	case *ast.ArrowFunctionLiteral:
		node = fn
		async = fn.Async
	default:
		return errors.New("$background.run: fn must be a function")
	}
	if async || generator || containsAwait(node) {
		return errors.New(asyncNotSupportedMessage)
	}
	return nil
}

// containsAwait walks an AST for await expressions (including inside nested
// functions and classes) and for-await loops.
func containsAwait(root ast.Node) bool {
	seen := map[uintptr]bool{}
	var walk func(v reflect.Value) bool
	walk = func(v reflect.Value) bool {
		if !v.IsValid() {
			return false
		}
		switch v.Kind() {
		case reflect.Interface:
			if v.IsNil() {
				return false
			}
			return walk(v.Elem())
		case reflect.Pointer:
			if v.IsNil() {
				return false
			}
			if v.CanInterface() {
				if n, ok := v.Interface().(ast.Node); ok {
					switch n := n.(type) {
					case *ast.AwaitExpression:
						return true
					case *ast.ForOfStatement:
						if n.Await {
							return true
						}
					}
				}
			}
			ptr := v.Pointer()
			if seen[ptr] {
				return false
			}
			seen[ptr] = true
			return walk(v.Elem())
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				field := v.Field(i)
				if !field.CanInterface() {
					continue
				}
				if walk(field) {
					return true
				}
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				if walk(v.Index(i)) {
					return true
				}
			}
		}
		return false
	}
	return walk(reflect.ValueOf(root))
}

func (b *Background) functionSource(vm *goja.Runtime, fn goja.Value) (string, error) {
	intr, intrErr := lookupIntrinsics(vm)
	if intrErr != nil {
		return "", errors.New("cannot read function source: runtime intrinsics are not initialized")
	}
	var result goja.Value
	var callErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				callErr = errors.New(errorText(r))
			}
		}()
		result, callErr = intr.functionToString(fn)
	}()
	if callErr != nil {
		return "", errors.New("cannot read function source: " + errorText(callErr))
	}
	if result == nil || goja.IsUndefined(result) || goja.IsNull(result) {
		return "", errors.New("cannot read function source: no source text")
	}
	source, ok := result.Export().(string)
	if !ok {
		return "", errors.New("cannot read function source: source is not a string")
	}
	return source, nil
}

func capacityMessage(running, waiting, maxQueued int) string {
	if maxQueued == 0 {
		return fmt.Sprintf("$background.run: %d background calls are already running (the limit for this app)", running)
	}
	return fmt.Sprintf("$background.run: %d background calls are running and %d are waiting (the limit for this app)", running, waiting)
}

func (b *Background) execute(task *task, active *activeCall, run func(func(vm *goja.Runtime) error) error) {
	// Register finish first so it runs last and cannot be skipped by an
	// earlier panic. finish itself swallows any panic of its own.
	defer b.finish(task, active)
	defer func() {
		if r := recover(); r != nil {
			b.logRecovered(task.label, "panic: ", r)
		}
	}()

	b.mu.Lock()
	terminated := b.terminated
	b.mu.Unlock()
	if terminated {
		b.logInterrupted(task.label, shutdownMessage, "")
		return
	}

	err := run(func(vm *goja.Runtime) error {
		// Guarantee that nothing panics out of the callback passed to the
		// executor pool, where an escaping panic would lose the runtime.
		defer func() {
			if r := recover(); r != nil {
				b.logRecovered(task.label, "panic: ", r)
			}
		}()
		b.executeOnVM(vm, task, active)
		return nil
	})
	if err != nil {
		b.logFailure(task.label, errorText(err))
	}
}

type execOutcome struct {
	failed   bool
	panicked bool
	skipped  bool
	promise  bool
	text     string
}

func (b *Background) executeOnVM(vm *goja.Runtime, task *task, active *activeCall) {
	var (
		timerMu      sync.Mutex
		timerStopped bool
		timedOut     bool
		timer        *time.Timer
	)
	stopTimer := func() bool {
		timerMu.Lock()
		timerStopped = true
		fired := timedOut
		timerMu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		// Clear any interrupt still pending from a timeout or shutdown so the
		// pooled runtime comes back clean.
		vm.ClearInterrupt()
		return fired
	}
	stopped := false
	stop := func() bool {
		if stopped {
			return false
		}
		stopped = true
		return stopTimer()
	}
	// Never leave the timer armed if something unexpected panics before the
	// normal stop below.
	defer func() {
		if !stopped {
			stop()
		}
	}()

	// Arm the timer before the first touch of the runtime (attach), so all
	// tenant code -- RunProgram, data conversion, the call, error text
	// extraction and thenable checks -- runs under MaxLifetime.
	timer = time.AfterFunc(b.cfg.MaxLifetime, func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if timerStopped {
			return
		}
		timedOut = true
		vm.Interrupt(lifetimeMessage(b.cfg.MaxLifetime))
	})

	outcome := func() (out execOutcome) {
		attached := false
		defer func() {
			if r := recover(); r != nil {
				// errorText guards conversion of the recovered value, which
				// may be a goja.Exception running tenant toString code.
				out = execOutcome{failed: true, panicked: true, text: errorText(r)}
			}
			if attached {
				active.detach()
			}
		}()
		if !active.attach(vm) {
			return execOutcome{skipped: true}
		}
		attached = true

		// attach clears a pending idle interrupt under the call's mutex. If
		// the lifetime timer fired before that clear, re-raise it here instead
		// of losing the timeout.
		timerMu.Lock()
		fired := timedOut && !timerStopped
		timerMu.Unlock()
		if fired {
			vm.Interrupt(lifetimeMessage(b.cfg.MaxLifetime))
		}

		if b.afterAttachForTest != nil {
			b.afterAttachForTest()
		}

		return b.callOnVM(vm, task, active)
	}()

	didTimeout := stop()

	switch {
	case outcome.skipped:
		b.logInterrupted(task.label, shutdownMessage, "")
	case !outcome.failed:
		if outcome.promise {
			b.logPromiseResult(task.label)
		}
	case outcome.panicked:
		b.logFailure(task.label, "panic: "+outcome.text)
	case active.stopReason() != "":
		b.logInterrupted(task.label, active.stopReason(), outcome.text)
	case didTimeout:
		b.logInterrupted(task.label, lifetimeMessage(b.cfg.MaxLifetime), outcome.text)
	default:
		b.logFailure(task.label, outcome.text)
	}
}

func (b *Background) callOnVM(vm *goja.Runtime, task *task, active *activeCall) execOutcome {
	fnValue, err := vm.RunProgram(task.program)
	if err != nil {
		return execOutcome{failed: true, text: errorText(err)}
	}
	fn, ok := goja.AssertFunction(fnValue)
	if !ok {
		return execOutcome{failed: true, text: "function value is not callable"}
	}

	var args []goja.Value
	if task.hasData {
		parsed, parseErr := parseData(vm, task.dataJSON)
		if parseErr != nil {
			return execOutcome{failed: true, text: errorText(parseErr)}
		}
		args = append(args, parsed)
	}

	// Keep the invocation a plain program run + AssertFunction call. It does
	// not touch $app or __args (which upstream hook invocation sets and a
	// platform host's per-call deadline installed in OnInit may watch for), so
	// a host deadline sees only a compiled function expression and a direct
	// call with this=undefined and at most the JSON-parsed data argument.
	result, callErr := fn(goja.Undefined(), args...)
	if callErr != nil {
		return execOutcome{failed: true, text: errorText(callErr)}
	}

	// Background calls are synchronous; a returned thenable is abandoned and
	// reported, not awaited.
	thenable, checkErr := isThenable(result)
	if checkErr != "" {
		return execOutcome{failed: true, text: checkErr}
	}
	if thenable {
		return execOutcome{promise: true}
	}
	return execOutcome{}
}

func isThenable(result goja.Value) (thenable bool, checkErr string) {
	if result == nil || goja.IsUndefined(result) || goja.IsNull(result) {
		return false, ""
	}
	obj, ok := result.(*goja.Object)
	if !ok {
		return false, ""
	}
	var thenVal goja.Value
	func() {
		defer func() {
			if r := recover(); r != nil {
				thenable = false
				checkErr = errorText(r)
			}
		}()
		thenVal = obj.Get("then")
	}()
	if checkErr != "" {
		return false, checkErr
	}
	if thenVal == nil || goja.IsUndefined(thenVal) || goja.IsNull(thenVal) {
		return false, ""
	}
	if _, ok := goja.AssertFunction(thenVal); ok {
		return true, ""
	}
	return false, ""
}

func (b *Background) finish(finished *task, active *activeCall) {
	defer func() { _ = recover() }()
	defer b.redeemGate(finished)

	var (
		nextTask   *task
		nextActive *activeCall
		run        func(func(vm *goja.Runtime) error) error
	)

	b.mu.Lock()
	delete(b.active, active)
	if b.running > 0 {
		b.running--
	}
	if !b.terminated && len(b.queue) > 0 && b.running < b.cfg.MaxConcurrent {
		nextTask = b.queue[0]
		b.queue[0] = nil
		b.queue = b.queue[1:]
		if len(b.queue) == 0 {
			b.queue = nil
		}
		nextActive = &activeCall{}
		b.active[nextActive] = struct{}{}
		b.running++
		run = b.run
	}
	b.mu.Unlock()

	if nextTask != nil {
		go b.execute(nextTask, nextActive, run)
	}
}

func (b *Background) redeemGate(task *task) {
	if task.gateDone == nil {
		return
	}
	task.gateOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				b.logRecovered(task.label, "background gate done panic: ", r)
			}
		}()
		task.gateDone()
	})
}

func (b *Background) onTerminate(isRestart bool) {
	b.shutdown()
	if isRestart {
		b.mu.Lock()
		b.restartPending = true
		b.mu.Unlock()
	}
}

func (b *Background) rearmAfterRestart() {
	b.mu.Lock()
	if b.restartPending {
		b.restartPending = false
		b.terminated = false
	}
	b.mu.Unlock()
}

func (b *Background) shutdown() {
	b.mu.Lock()
	if b.terminated {
		b.mu.Unlock()
		return
	}
	b.terminated = true
	active := make([]*activeCall, 0, len(b.active))
	for call := range b.active {
		active = append(active, call)
	}
	queued := b.queue
	b.queue = nil
	b.mu.Unlock()

	for _, call := range active {
		call.interrupt(shutdownMessage)
	}
	for _, task := range queued {
		b.logDropped(task.label)
		b.redeemGate(task)
	}
}

type task struct {
	label    string
	program  *goja.Program
	dataJSON string
	hasData  bool

	gateDone func()
	gateOnce sync.Once
}

// activeCall tracks one accepted call so shutdown can interrupt the runtime it
// is currently using without racing the end of the call.
type activeCall struct {
	mu      sync.Mutex
	vm      *goja.Runtime
	stopped bool
	reason  string
}

func (c *activeCall) attach(vm *goja.Runtime) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return false
	}
	c.vm = vm
	// Clear a pending interrupt left on an idle pooled runtime from an
	// earlier use; a shutdown interrupt cannot slip in here because interrupt
	// takes the same mutex.
	vm.ClearInterrupt()
	return true
}

func (c *activeCall) detach() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm != nil {
		// Clear once more under the same lock as interrupt: a shutdown that
		// raced the end of the call cannot leave a pending interrupt on the
		// idle runtime when the pool reuses it.
		c.vm.ClearInterrupt()
		c.vm = nil
	}
}

func (c *activeCall) interrupt(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.stopped = true
	c.reason = reason
	if c.vm != nil {
		c.vm.Interrupt(reason)
	}
}

func (c *activeCall) stopReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

func callGate(gate func() (done func(), err error)) (done func(), err error) {
	defer func() {
		if r := recover(); r != nil {
			done = nil
			err = errors.New("background gate panic: " + errorText(r))
		}
	}()
	return gate()
}

func (b *Background) serializeData(vm *goja.Runtime, value goja.Value) (string, error) {
	intr, intrErr := lookupIntrinsics(vm)
	if intrErr != nil {
		return "", errors.New("$background.run: data is not JSON-serialisable: JSON.stringify is not available")
	}
	// Use the captured original JSON.stringify, not the runtime's current JSON
	// global, so a tenant replacement cannot run here. The intrinsic itself
	// legitimately runs tenant toJSON methods and getters, in the caller's
	// request under the host's hook deadline.
	var raw goja.Value
	var callErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				raw = nil
				callErr = errors.New(errorText(r))
			}
		}()
		raw, callErr = intr.jsonStringify(goja.Undefined(), value)
	}()
	if callErr != nil {
		return "", fmt.Errorf("$background.run: data is not JSON-serialisable: %s", errorText(callErr))
	}
	if raw == nil || goja.IsUndefined(raw) || goja.IsNull(raw) {
		return "", errors.New("$background.run: data is not JSON-serialisable (JSON.stringify returned undefined)")
	}
	rawStr, ok := raw.Export().(string)
	if !ok {
		return "", errors.New("$background.run: data is not JSON-serialisable (JSON.stringify returned a non-string)")
	}
	if len(rawStr) > b.cfg.MaxDataBytes {
		return "", fmt.Errorf(
			"$background.run: data is too large (%d bytes; limit is %d bytes)",
			len(rawStr), b.cfg.MaxDataBytes,
		)
	}
	return rawStr, nil
}

// parseData parses the serialised data in Go (encoding/json + Runtime.ToValue)
// rather than calling JSON.parse, which tenant code may have replaced on a
// pooled runtime.
func parseData(vm *goja.Runtime, raw string) (value goja.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			value = nil
			err = errors.New("background data parse failed: " + errorText(r))
		}
	}()
	var decoded any
	if decodeErr := json.Unmarshal([]byte(raw), &decoded); decodeErr != nil {
		return nil, fmt.Errorf("background data parse failed: %v", decodeErr)
	}
	return vm.ToValue(decoded), nil
}

// errorText is the single helper for turning an error or recovered panic value
// into log text. Converting a goja.Exception runs tenant code (the thrown
// value's toString), so the conversion is guarded: any panic falls back to a
// constant instead of escaping and crashing the process.
func errorText(v any) (text string) {
	text = fallbackErrorText
	defer func() {
		if recover() != nil {
			text = fallbackErrorText
		}
	}()
	switch x := v.(type) {
	case nil:
		return "nil"
	case string:
		return x
	case error:
		var ex *goja.Exception
		if errors.As(x, &ex) {
			if val := ex.Value(); val != nil && !goja.IsUndefined(val) {
				return val.String()
			}
		}
		return x.Error()
	default:
		return fmt.Sprint(x)
	}
}

func throwJS(vm *goja.Runtime, message string) {
	panic(vm.NewTypeError("%s", message))
}

func lifetimeMessage(d time.Duration) string {
	return fmt.Sprintf("background call exceeded maximum lifetime of %s", d)
}

func truncateBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// functionLabel returns a cheap identifier for logs: the first line of the
// function source, collapsed and truncated to maxLabelBytes on a rune boundary.
func functionLabel(source string) string {
	line := source
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = line[:idx]
	}
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return "<anonymous>"
	}
	if len(line) <= maxLabelBytes {
		return line
	}
	const ellipsis = "..."
	return truncateBytes(line, maxLabelBytes-len(ellipsis)) + ellipsis
}

func truncateLogText(s string) string {
	if len(s) <= maxLoggedErrorBytes {
		return s
	}
	const ellipsis = "..."
	return truncateBytes(s, maxLoggedErrorBytes-len(ellipsis)) + ellipsis
}

func (b *Background) logFailure(label, text string) {
	b.logError("[background] background call failed", label, text)
}

func (b *Background) logInterrupted(label, reason, text string) {
	message := reason
	if text != "" {
		message = reason + ": " + text
	}
	b.logError("[background] background call interrupted", label, message)
}

func (b *Background) logRecovered(label, prefix string, r any) {
	defer func() { _ = recover() }()
	b.logFailure(label, prefix+errorText(r))
}

func (b *Background) logPromiseResult(label string) {
	b.logger().Error(
		promiseResultMessage,
		slog.String("fn", label),
	)
}

func (b *Background) logDropped(label string) {
	b.logger().Warn(
		"[background] background call dropped at shutdown before it started",
		slog.String("fn", label),
	)
}

func (b *Background) logError(msg, label, text string) {
	b.logger().Error(
		msg,
		slog.String("fn", label),
		slog.String("error", truncateLogText(text)),
	)
}

func (b *Background) logger() *slog.Logger {
	if logger := b.app.Logger(); logger != nil {
		return logger
	}
	return slog.Default()
}
