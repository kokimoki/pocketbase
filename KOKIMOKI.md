# How this repository is kept

This repository is kokimoki's distribution of [PocketBase](https://pocketbase.io): PocketBase's
source tree plus our own commits. [README.md](README.md) says what it is for. This file says
what we change and how.

PocketBase's own source lives at `https://ganigeorgiev.com/git/pocketbase/pocketbase`
(module `ganigeorgiev.com/pocketbase/pocketbase`; releases up to v0.40.6 were published as
`github.com/pocketbase/pocketbase`). PocketBase is MIT licensed; `LICENSE.md` is PocketBase's
and stays as it is.

## What is here

- One branch per PocketBase minor line that kokimoki runs: `kokimoki/0.43`, `kokimoki/0.40`.
  Each starts at an upstream release tag.
- On top of the upstream release: this file, our own `README.md`, the CI workflow, our
  packages in `kokimoki/`, and patches. Upstream's own release workflow is removed, because it would publish from this
  repository.
- Tags are `v<upstream version>-kokimoki.<n>`, for example `v0.43.1-kokimoki.1`. The module path
  is upstream's and is not changed, so a Go module uses a line through a `replace` directive.

## Patches

A patch is one commit with its own test, marked `// kokimoki: <issue>` where it changes
upstream code. A patch is accepted only if it is one of:

- a security fix,
- a bug fix,
- a small extension point that code outside the tree needs,
- a performance improvement that a measurement on our own workload shows and that changes no
  behaviour.

A patch stays minimal and backward-compatible, so that taking a new PocketBase release stays a
small merge. We do not submit patches to the PocketBase project. When PocketBase ships its own
fix or equivalent, our patch is dropped. Product and hosting logic does not go into
PocketBase's tree.

At a base tag (`-kokimoki.1`) a branch carries no patches.

## Patches on this branch

- `plugins/jsvm`: `jsvm.Config.OnExecutors` lets another Go package run code on the hook
  runtimes, with the same bindings and `OnInit`, also when an app has no hook files. An extension
  point for packages outside this tree. Since `v0.43.1-kokimoki.2`.
- `tools/cron`: keep `Cron.Start`'s ticker in a local variable so `Cron.Stop` clearing `c.ticker` does not race with reading the ticker channel.
- `plugins/jsvm` (#497): the hook runtime pool can grow from `HooksPoolSize` up to `HooksPoolMaxSize` reusable runtimes and drops idle extras after `HooksPoolIdleTimeout` (default 60 s) on a single timer, with no timer at base size or in the default fixed configuration; an expired free extra is reused before building a new one, new runtimes are built outside the pool lock under a max-size reservation, and `Config.OnPoolStats` gives an embedding package a cheap getter for the live pooled and busy runtime counts. With pool size 1 and 8 parallel callers each requiring a ~20 KB module, `BenchmarkPoolConcurrentRequire` improves from 18473 ns/op, 18137 B/op, 30 allocs/op (max=0) to 3296 ns/op, 1411 B/op, 17 allocs/op (max=8).
- `apis/realtime.go` + `tools/subscriptions` (#518): `DefaultClient.HasSubscriptionPrefix` checks the broadcast prefixes under the client read lock without allocating, and `realtimeBroadcastRecord` skips clients that have no matching subscription. With 0, 2,500 and 10,000 idle clients each subscribed to an unrelated collection, `BenchmarkRealtimeBroadcastIdleClients` improves from 193066 ns/op, 10978 B/op, 246 allocs/op (0 clients); 2160353 ns/op, 1068972 B/op, 32833 allocs/op (2,500); 8485399 ns/op, 4212649 B/op, 130539 allocs/op (10,000) to 254437 ns/op, 11042 B/op, 246 allocs/op (0); 795194 ns/op, 56337 B/op, 330 allocs/op (2,500); 1664959 ns/op, 189192 B/op, 530 allocs/op (10,000).

## Our packages

kokimoki's own code lives in the nested module `kokimoki/`
(`github.com/kokimoki/pocketbase/kokimoki`), tagged `kokimoki/vX.Y.Z`. It
imports the PocketBase module above through a `replace` to `../` and does not
change upstream's tree. `background` adds `$background.run(fn, data)` on the
JSVM hook runtimes so a hook can start work on an executor that outlives the
hook, with a concurrency cap, a bounded FIFO wait queue and a maximum lifetime;
calls are not durable, running calls are interrupted on app shutdown and waiting
calls are dropped. `pages` adds built-in file-based pages from a
host-supplied `pb_pages` `fs.FS` (ETS/EJS/Markdown templates, layouts, includes,
`.ts` page code and endpoints, middleware, error/404 pages and static files) on
the same hook runtimes, synchronous only and without a build step. It refuses
async functions, Promises and plugin/TSX features with clear errors and keeps
all file access inside the host-supplied `fs.FS`. `middleware` adds
`routerUseBefore(...fns)`: each global Before function runs on a pooled hook
runtime and the runtime is released before Go calls `e.Next()`, unlike
`routerUse` whose `e.next()` keeps the runtime busy for the whole request. A
Before function aborts by throwing or writing the response; calling `e.next()`
inside it throws a clear error (and fails the request even if caught); async
functions and generators are refused; `e.set`, `e.event.extra` and records
(fields, custom data, expand) accept plain data only (runtime-bound JS objects
and funcs are rejected, best-effort), and values reach later handlers when they
are Go-representable (JS object identity does not survive). It uses the same
`OnInit`/`OnExecutors` extension point and supports the host `AroundRun`
deadline hook or a `Timeout`.

## Security fixes

Upstream patches its newest minor line. kokimoki's goal is that every line listed above gets
security fixes: upstream's patch release where there is one, a backport to the older lines, and
a patch ahead of upstream when a fix cannot wait. A line that is no longer patched is retired
and its branch is marked as such here.

Report a vulnerability in upstream PocketBase to upstream, as `SECURITY.md` says. Report a
problem that exists only in this repository's patches through this repository's
[security advisories](https://github.com/kokimoki/pocketbase/security/advisories/new).

## Taking a new upstream release

1. Fetch the release tag from upstream.
2. For a patch release on an existing line, merge the tag into that line's branch. For a new
   minor line, create `kokimoki/<line>` at the tag and reapply the patches that still apply.
3. Run `go test ./...` and `go vet -structtag=false ./...`; every upstream test passes
   unmodified. The `structtag` check is off because one upstream test fixture tags an
   unexported field on purpose.
4. Tag `v<upstream version>-kokimoki.1`.
