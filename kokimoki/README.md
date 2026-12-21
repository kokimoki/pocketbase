# kokimoki pocketbase module

`github.com/kokimoki/pocketbase/kokimoki` is kokimoki's nested Go module that
builds on top of our PocketBase fork (`ganigeorgiev.com/pocketbase/pocketbase`,
replaced with `../` in this repository). The PocketBase tree stays upstream's;
this module holds kokimoki's own packages and the standalone binary.

It is tagged as `kokimoki/vX.Y.Z` (independent of PocketBase's
`vX.Y.Z-kokimoki.N` tags).

## What it adds over upstream

- `background`: `$background.run(fn, data)` on every JSVM hook runtime, so a
  hook can start work that outlives the request or hook that started it.
- `middleware`: `routerUseBefore(...fns)`, global JS request middleware whose
  functions run on a pooled hook runtime that is released before the request
  continues, unlike `routerUse` whose `e.next()` holds the runtime for the
  whole request (including long-lived SSE connections).
- `pages`: built-in file-based pages from a host-supplied `pb_pages` `fs.FS`
  (ETS/EJS/Markdown templates, layouts, includes, `.ts` page code/endpoints,
  middleware, static files and `+error`/`+404`) on the same hook runtimes.
- `cmd/pocketbase`: a standalone binary mirroring upstream's `examples/base`
  (jsvm, migratecmd, static public dir) with our packages registered and no
  auto-update command.

When hosted inside kokimoki's platform wrapper, the app composes its own
`jsvm.Config.OnInit`/`OnExecutors` with ours and supplies `background.Config`
(including its `Gate`) and `middleware.Config` (including `AroundRun`), so
concurrency limits, deadlines and logging are controlled by the host; the
standalone binary uses the package defaults (or its flags). Our packages only
use PocketBase's public API and `jsvm.Config.OnInit`/`OnExecutors`.

## `background` package

```go
bg := background.New(app, background.Config{
    MaxConcurrent:  4,                // <=0 means 4
    MaxQueued:      0,                // <=0 means no queue; over the cap throws
    MaxLifetime:    15 * time.Minute, // <=0 means 15 minutes
    MaxDataBytes:   256 * 1024,       // <=0 means 256 KiB
    MaxSourceBytes: 256 * 1024,       // <=0 means 256 KiB
    Gate:           nil,              // optional host observer/veto
})

jsvm.MustRegister(app, jsvm.Config{
    // ... hooks/migrations config ...
    OnInit:      bg.OnInit,
    OnExecutors: bg.OnExecutors,
})
```

### JS API

`$background.run(fn, data)` returns at once (it returns nothing). `fn(data)`
is serialised from its source text (via the runtime's original
`Function.prototype.toString`, not a tenant-replaceable `toString` property)
and runs on a hook executor runtime on its own goroutine, like PocketBase's
own hook handlers: it cannot see the calling hook's local variables, and
`require` must be called inside `fn`. Functions must be synchronous: async
functions, generators and a body containing `await` are refused in the caller
with `$background.run: fn must be a synchronous function (async functions and
promises are not supported)`, and a call that returns a thenable is logged at
error level and not awaited. Native and bound functions are refused. `data` is
optional; it must survive the runtime's original `JSON.stringify` in the caller
(cycles, functions and other non-JSON values throw in the caller) and its
serialised size is capped by `MaxDataBytes`; the function source size is capped
by `MaxSourceBytes`. In the executor the data is parsed in Go (`encoding/json`
and `Runtime.ToValue`), not through the tenant-replaceable `JSON.parse`, before
`fn(data)` is called.

At most `MaxConcurrent` calls run at once. When all slots are busy, a call
waits in a bounded in-memory FIFO queue of up to `MaxQueued` accepted calls and
starts as soon as a slot frees (`$background.run` still returns at once and
returns nothing). Waiting calls start in acceptance order and hold only their
compiled program and JSON data string, no runtime. When the queue is full too,
`$background.run` throws in the caller:

```
$background.run: <N> background calls are running and <M> are waiting (the limit for this app)
```

With `MaxQueued` zero or negative there is no queue, and a call over the cap
throws using the original message:

```
$background.run: <N> background calls are already running (the limit for this app)
```

`MaxLifetime` bounds a single call's running time from when it starts on a
runtime (not from when it was accepted), including the executor setup, the
call, and extracting error text; a call that runs longer than `MaxLifetime` is
interrupted and logged. A JS throw, an interrupt, or a Go panic inside the call
is recovered inside the executor and logged through the app's logger; nothing is
retried. `Running()` reports calls on a runtime and `Waiting()` reports calls in
the queue. The host `Gate` is called when a call is accepted (whether it will
start or wait), and its `done` is called once when the call ends, including a
waiting call dropped at shutdown.

`MaxLifetime` bounds one call, not a chain: a background function that
re-submits itself can keep running new calls and keep the host `Gate` busy; the
host's `Gate` is what can refuse such a chain. An interrupt does not stop a
blocking Go binding (`sleep`, `$http.send`): the call's slot is held until the
native call returns.

Calls are **not durable**: waiting calls are as non-durable as running ones. If
the app stops, running calls are interrupted and never resumed, and waiting
calls are dropped without starting (each logged at warn level with its label).
Save the job before starting the call and reconcile records left `running` on a
schedule, as in this complete record-pattern example:

```js
// pb_hooks/main.pb.js

routerAdd("POST", "/jobs", (e) => {
  const body = e.requestInfo().body;

  // Save the job record first so the work is traceable.
  const job = new Record($app.findCollectionByNameOrId("jobs"));
  job.set("status", "running");
  job.set("payload", body);
  $app.save(job);

  // Start the work; run() returns immediately and the response is sent while
  // the background call runs or waits in the queue when the app is busy.
  try {
    $background.run((data) => {
      // require() must be called inside the background function.
      const record = $app.findRecordById("jobs", data.recordId);
      // ... do the work ...
      record.set("status", "done");
      $app.save(record);
    }, { recordId: job.id }); // data arrives as a fresh parsed object
  } catch (err) {
    // e.g. the queue is full or the app is shutting down.
    job.set("status", "queued");
    $app.save(job);
    return e.json(503, { error: err.message });
  }

  return e.json(202, { id: job.id });
});

// Once a minute, pick up records left "running" (e.g. after a restart).
// In production narrow this with a heartbeat/updated filter so a job that is
// legitimately still running is not started twice.
cronAdd("requeue-jobs", "* * * * *", () => {
  const running = $app.findRecordsByFilter(
    "jobs",
    "status = 'running'",
    "-created",
    100,
    0,
  );

  for (const job of running) {
    $background.run((data) => {
      const record = $app.findRecordById("jobs", data.recordId);
      // ... resume or retry the work ...
      record.set("status", "done");
      $app.save(record);
    }, { recordId: job.id });
  }
});
```

## `middleware` package

```go
mw := middleware.New(app, middleware.Config{
    // AroundRun wraps each Before function execution. Optional; when set the
    // host owns execution deadlines and Timeout is ignored.
    AroundRun: nil,
    // Timeout interrupts a Before function when AroundRun is nil (0 = none).
    // Request-context cancellation also interrupts it.
    Timeout: 0,
})

jsvm.MustRegister(app, jsvm.Config{
    // ... hooks/migrations config ...
    OnInit:      mw.OnInit,
    OnExecutors: mw.OnExecutors,
})
```

`routerUseBefore(...fns)` is registered at load time like `routerUse`; calling
it later (for example from a route handler) throws
`routerUseBefore must be called while hooks load, not from a handler` and binds
nothing. It accepts JS functions only, not native Go handlers such as
`$apis.requireAuth()` or `$apis.bodyLimit(...)`: the functions are serialized
from source and run on pooled runtimes, which native Go middleware cannot be
(register native Go middleware on the router directly instead).

Like `routerUse`/`routerAdd`, functions are re-evaluated from their source text
on each runtime, so they cannot close over loader-scope variables; call
`require` inside the function when needed. Functions must be synchronous:
`async` functions, `await`, `for await` and top-level generator functions are
refused at registration with a `TypeError`. A function that returns any Promise,
thenable, iterator or generator object fails the request with a 500 error
instead of continuing the chain (a generator declared and used inside a
synchronous function is fine). A Promise created but not returned is not
awaited and does not stop the request.

Calling a native Go middleware inline inside a Before function (for example
`$apis.requireAuth().func(e)` or `$apis.bodyLimit(...).func(e)`) is not
supported: it calls `e.Next()` inside the Before function, which is detected as
a violation and fails the request. Check the request state directly instead,
for example inspect `e.auth` and `throw new UnauthorizedError(...)` or
`throw new ForbiddenError(...)`; register native Go middleware on the router
directly when it must stay in the chain.

Each `fn(e)` runs on a pooled hook executor runtime; when it returns the runtime
is released and only then does Go call `e.Next()`, so a slow or long-lived
downstream handler (for example `GET /api/realtime`) does not keep a hook
runtime busy. Several functions run in registration order, and calls follow
registration order relative to `routerUse` middleware too.

A Before function aborts the request the same ways a handler can: by throwing
(`throw new ForbiddenError("...")`) or by writing the response itself
(`return e.json(403, {...})`, `e.redirect(...)`, ...). If the response was
written, the chain stops and `e.Next()` is not called. Setting only headers
does not write the response, so a function that only sets headers lets the
request continue. Calling `e.next()` inside a Before function throws:

```
routerUseBefore functions must not call e.next(); the request continues after the function returns
```

It never advances the chain inside the JS call, even if the error is caught
(the request fails with 500), and after the function returns the middleware
calls `e.Next()` once (when nothing was written). Values set with
`e.set("k", v)` are readable by later middleware, Go handlers and `routerAdd`
handlers with `e.get("k")`. `e.set` accepts plain data only: strings, numbers,
bools, nil, `time.Time`, arrays and plain objects/maps of those. JS functions,
Go funcs and other runtime-bound objects (Promises, Proxies, nested objects
containing functions) are rejected with a 500 error naming the key, including
in-place mutations of pre-existing containers; values nested beyond the
verification depth limit are rejected as "too deeply nested to verify". The
same plain-data rule applies to `e.event.extra` and to records (`*core.Record`
via `e.auth` or `e.set`, including their custom data, field values and
`Expand()`).

This plain-data check is best-effort: it covers the event store,
`e.event.extra`, `e.auth` and records (fields, custom data, expand). Anything
else an app reaches and mutates (for example `e.app.store()`, which upstream
hooks can misuse the same way, or `e.requestInfo()`, where mutating the cached
request info with a function is not checked) is the author's responsibility:
never hand a function or runtime object to a later handler. The plain-data
check walks what is in the event store on each Before function, so do not keep
very large objects there. JS object identity does not survive: each execution
runs on a pooled runtime and the next handler may run on another runtime, so
pass plain data, not functions, class instances or shared object references.

## `pages` package

`pages.New(app, pages.Config{FS: os.DirFS(pbPagesDir), Watch: app.IsDev()})`
registers built-in file-based pages on the jsvm hook runtimes through
`OnInit`/`OnExecutors`, reading only the `fs.FS` the host passes. It is
synchronous only: templates are parsed and types stripped once at table build,
compiled `*goja.Program` values are shared across runtimes, and async/plugin/
TSX features are refused with clear errors; see
[`pages/README.md`](pages/README.md) and
[`pages/COMPATIBILITY.md`](pages/COMPATIBILITY.md).

## Standalone binary

```sh
cd kokimoki
CGO_ENABLED=0 go build -o pocketbase ./cmd/pocketbase
./pocketbase --version   # includes the upstream PocketBase version
```
