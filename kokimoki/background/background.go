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
// MaxLifetime bounds the time a call runs on a runtime, measured from when it
// starts. Gate observes acceptance and completion of both running and waiting
// calls. Running reports calls on a runtime and Waiting reports queued calls.
package background

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
)

const (
	defaultMaxConcurrent = 4
	defaultMaxLifetime   = 15 * time.Minute

	// scriptName is the name given to compiled background programs so goja
	// stack traces look like PocketBase's own handler programs.
	scriptName = "pb.js"

	shutdownMessage = "background call interrupted: the app is shutting down"
	shutdownError   = "the app is shutting down"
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

	// Gate lets a host observe and veto accepted calls: it is called when a
	// call is accepted (before it starts or waits) and returns a function to
	// call when the call ends on any path, or an error to refuse acceptance
	// (the error message is thrown to the JS caller). It is optional.
	Gate func() (done func(), err error)
}

// Background owns the $background API and the lifetime/concurrency state for
// all runtimes that use it.
type Background struct {
	app core.App
	cfg Config

	// acceptMu serialises acceptance so capacity checks and FIFO order stay
	// consistent across Gate calls (b.mu is not held while Gate runs).
	acceptMu sync.Mutex

	mu         sync.Mutex
	run        func(call func(vm *goja.Runtime) error) error
	running    int
	queue      []*task
	terminated bool
	active     map[*activeCall]struct{}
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

	b := &Background{
		app:    app,
		cfg:    cfg,
		active: map[*activeCall]struct{}{},
	}

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		b.shutdown()
		return e.Next()
	})

	return b
}

// OnInit installs $background on a JS runtime. Compose it into jsvm.Config.
func (b *Background) OnInit(vm *goja.Runtime) {
	api := vm.NewObject()
	api.Set("run", func(call goja.FunctionCall) goja.Value {
		b.runFromJS(vm, call)
		return goja.Undefined()
	})
	vm.Set("$background", api)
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

	// Converting the function value to a string calls Function.prototype.toString,
	// exactly like upstream's on* bindings do when they receive `callback string`.
	// The string is compiled now and only run on the executor runtime, so the
	// function cannot see the caller's locals and must require() its own modules.
	source := fnArg.String()
	program, err := goja.Compile(scriptName, "("+source+")", true)
	if err != nil {
		throwJS(vm, "$background.run: invalid function source: "+jsErrorText(err))
	}

	task := &task{
		label:   functionLabel(source),
		program: program,
	}

	// data is optional; an explicit undefined is the same as omitting it.
	if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) {
		raw, serErr := serializeData(vm, call.Argument(1))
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
			throwJS(vm, gateErr.Error())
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

func capacityMessage(running, waiting, maxQueued int) string {
	if maxQueued == 0 {
		return fmt.Sprintf("$background.run: %d background calls are already running (the limit for this app)", running)
	}
	return fmt.Sprintf("$background.run: %d background calls are running and %d are waiting (the limit for this app)", running, waiting)
}

func (b *Background) execute(task *task, active *activeCall, run func(func(vm *goja.Runtime) error) error) {
	defer func() {
		if r := recover(); r != nil {
			b.logFailure(task.label, fmt.Errorf("panic: %v", r), active)
		}
		b.finish(task, active)
	}()

	b.mu.Lock()
	terminated := b.terminated
	b.mu.Unlock()
	if terminated {
		b.logInterrupted(task.label, shutdownMessage, nil)
		return
	}

	err := run(func(vm *goja.Runtime) error {
		if !active.attach(vm) {
			b.logInterrupted(task.label, shutdownMessage, nil)
			return nil
		}
		defer active.detach()

		b.executeOnVM(vm, task, active)
		return nil
	})
	if err != nil {
		b.logFailure(task.label, err, active)
	}
}

func (b *Background) executeOnVM(vm *goja.Runtime, task *task, active *activeCall) (retErr error) {
	var (
		timerMu      sync.Mutex
		timerStopped bool
		timedOut     bool
		timer        *time.Timer
	)

	// stopTimer prevents the timer callback from calling vm.Interrupt after we
	// clear the interrupt, and clears any interrupt that fired while the
	// program was unwinding (the pooled runtime must come back clean).
	stopTimer := func() bool {
		timerMu.Lock()
		timerStopped = true
		fired := timedOut
		timerMu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		vm.ClearInterrupt()
		return fired
	}

	// Recover inside the executor call: a Go panic must not escape into the
	// jsvm pool, where it would leak the runtime instead of returning it.
	defer func() {
		if r := recover(); r != nil {
			stopTimer()
			b.logFailure(task.label, fmt.Errorf("panic: %v", r), active)
			retErr = nil
		}
	}()

	// The runtime may have a pending interrupt from an earlier idle use; the
	// jsvm tests pin that goja keeps such an interrupt until cleared.
	vm.ClearInterrupt()

	fnValue, err := vm.RunProgram(task.program)
	if err != nil {
		b.logFailure(task.label, err, active)
		return nil
	}
	fn, ok := goja.AssertFunction(fnValue)
	if !ok {
		b.logFailure(task.label, errors.New("function value is not callable"), active)
		return nil
	}

	var args []goja.Value
	if task.hasData {
		parsed, parseErr := parseData(vm, task.dataJSON)
		if parseErr != nil {
			b.logFailure(task.label, parseErr, active)
			return nil
		}
		args = append(args, parsed)
	}

	timer = time.AfterFunc(b.cfg.MaxLifetime, func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if timerStopped {
			return
		}
		timedOut = true
		vm.Interrupt(lifetimeMessage(b.cfg.MaxLifetime))
	})

	// Keep the invocation a plain program run + AssertFunction call. It does
	// not touch $app or __args (which upstream hook invocation sets and a
	// platform host's per-call deadline installed in OnInit may watch for), so
	// a host deadline sees only a compiled function expression and a direct
	// call with this=undefined and at most the JSON-parsed data argument.
	_, callErr := fn(goja.Undefined(), args...)
	didTimeout := stopTimer()

	if callErr == nil {
		return nil
	}
	if reason := active.stopReason(); reason != "" {
		b.logInterrupted(task.label, reason, callErr)
		return nil
	}
	if didTimeout {
		b.logInterrupted(task.label, lifetimeMessage(b.cfg.MaxLifetime), callErr)
		return nil
	}
	b.logFailure(task.label, callErr, active)
	return nil
}

func (b *Background) finish(finished *task, active *activeCall) {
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
	b.redeemGate(finished)
}

func (b *Background) redeemGate(task *task) {
	if task.gateDone == nil {
		return
	}
	task.gateOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				b.logFailure(task.label, fmt.Errorf("background gate done panic: %v", r), nil)
			}
		}()
		task.gateDone()
	})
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
			err = fmt.Errorf("background gate panic: %v", r)
		}
	}()
	return gate()
}

func serializeData(vm *goja.Runtime, value goja.Value) (string, error) {
	stringify, err := jsonMethod(vm, "stringify")
	if err != nil {
		return "", fmt.Errorf("$background.run: data is not JSON-serialisable: %v", err)
	}
	raw, callErr := stringify(goja.Undefined(), value)
	if callErr != nil {
		return "", fmt.Errorf("$background.run: data is not JSON-serialisable: %s", jsErrorText(callErr))
	}
	if goja.IsUndefined(raw) {
		return "", errors.New("$background.run: data is not JSON-serialisable (JSON.stringify returned undefined)")
	}
	return raw.String(), nil
}

func parseData(vm *goja.Runtime, raw string) (goja.Value, error) {
	parse, err := jsonMethod(vm, "parse")
	if err != nil {
		return nil, fmt.Errorf("background data parse failed: %v", err)
	}
	value, callErr := parse(goja.Undefined(), vm.ToValue(raw))
	if callErr != nil {
		return nil, fmt.Errorf("background data parse failed: %s", jsErrorText(callErr))
	}
	return value, nil
}

func jsonMethod(vm *goja.Runtime, name string) (goja.Callable, error) {
	jsonVal := vm.Get("JSON")
	jsonObj, ok := jsonVal.(*goja.Object)
	if !ok {
		return nil, errors.New("JSON object is not available")
	}
	method, ok := goja.AssertFunction(jsonObj.Get(name))
	if !ok {
		return nil, fmt.Errorf("JSON.%s is not callable", name)
	}
	return method, nil
}

func jsErrorText(err error) string {
	var ex *goja.Exception
	if errors.As(err, &ex) {
		if v := ex.Value(); v != nil && !goja.IsUndefined(v) {
			return v.String()
		}
	}
	return err.Error()
}

func throwJS(vm *goja.Runtime, message string) {
	panic(vm.NewTypeError("%s", message))
}

func lifetimeMessage(d time.Duration) string {
	return fmt.Sprintf("background call exceeded maximum lifetime of %s", d)
}

// functionLabel returns a cheap identifier for logs: the first line of the
// function source, collapsed and truncated.
func functionLabel(source string) string {
	const maxLen = 100
	line := source
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = line[:idx]
	}
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return "<anonymous>"
	}
	runes := []rune(line)
	if len(runes) > maxLen {
		return string(runes[:maxLen]) + "..."
	}
	return line
}

func (b *Background) logFailure(label string, err error, call *activeCall) {
	b.logError("[background] background call failed", label, err)
}

func (b *Background) logInterrupted(label, reason string, err error) {
	message := reason
	if err != nil {
		message = reason + ": " + jsErrorText(err)
	}
	b.logError("[background] background call interrupted", label, errors.New(message))
}

func (b *Background) logDropped(label string) {
	b.logger().Warn(
		"[background] background call dropped at shutdown before it started",
		slog.String("fn", label),
	)
}

func (b *Background) logError(msg, label string, err error) {
	b.logger().Error(
		msg,
		slog.String("fn", label),
		slog.String("error", err.Error()),
	)
}

func (b *Background) logger() *slog.Logger {
	if logger := b.app.Logger(); logger != nil {
		return logger
	}
	return slog.Default()
}
