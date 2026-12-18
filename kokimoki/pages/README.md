# `pages` package

`pages` is kokimoki's built-in file-based pages package for PocketBase: it turns
a `pb_pages/` folder into server-rendered HTML pages, endpoints and static files
on the same JSVM hook runtimes that PocketBase already uses. It implements the
synchronous subset of PocketOne's `pb_pages` conventions on the hook runtimes,
with no boot file, no npm package and no build step. See
[`COMPATIBILITY.md`](COMPATIBILITY.md) for every documented ambiguity we resolved
and for the features that are refused with a clear error.

## Go API

```go
pg, err := pages.New(app, pages.Config{
    FS:     os.DirFS(filepath.Join(app.DataDir(), "../pb_pages")),
    Watch:  app.IsDev(), // polling watcher, off unless the host enables it
    // Env: func(name string) (string, bool) { ... }, // default os.LookupEnv
    // Logger: app.Logger(),
    // AroundRun: func(vm *goja.Runtime, run func() error) error { ... },
    // Timeout: 5 * time.Minute, // default interrupt deadline when AroundRun is nil
    // Scheme: func(r *http.Request) string { return "https" }, // behind a TLS proxy
})
if err != nil {
    // *pages.BuildError: .Problems lists every build problem (file: line: ...)
    var be *pages.BuildError
    if errors.As(err, &be) {
        for _, p := range be.Problems { log.Println(p) }
    }
    return err
}

jsvm.MustRegister(app, jsvm.Config{
    // hooks/migrations...
    OnInit: func(vm *goja.Runtime) {
        background.OnInit(vm); pg.OnInit(vm)
    },
    OnExecutors: func(run func(func(*goja.Runtime) error) error) {
        background.OnExecutors(run); pg.OnExecutors(run)
    },
})
```

`Config.FS` is the only way the package reads `pb_pages`; every route, static
file, include, asset, resolve, require and `ctx.res.file` stays inside that
`fs.FS`. A nil `FS` or a missing folder disables the package: `New` returns
without registering an `OnServe` hook or touching runtimes. Build errors (`api/`,
route conflicts, OUT features, template/TypeScript syntax errors and async
detected at compile time) are returned by `New` as `*BuildError`, whose
`Problems []error` slice holds every problem at once (`Error()` joins them with
newlines and `Unwrap() []error` exposes them to `errors.As`/`errors.Is`); each
problem names its file and line. `Reload()` rebuilds the route table and drops
stale compiled entries, keeping the previous table and logging the build errors
if the new tree is invalid. `Routes()` returns the current `RouteInfo` list for
diagnostics and tests. `OnInit` is a no-op; page state is passed as function
arguments and never installed as enumerable globals.

### Execution model

- Walking the tree, route matching, parsing templates into JS source, Markdown
  rendering and TypeScript stripping happen once in Go. Each template/code file
  is compiled once into a shared `*goja.Program` (ES2022 target; types stripped
  with esbuild, never checked).
- A request matches the route in Go (no JS), borrows a runtime through the
  jsvm executors `run`, and executes middleware, `load`/handlers, template and
  layouts inside that one `run` call. Fingerprinted asset URLs are checked
  before route matching. One top-level recover guarantees nothing panics out of
  the callback passed to `run` (so the jsvm pool never loses a busy runtime),
  and `vm.ClearInterrupt()` runs before and after. Responses are snapshotted and
  sealed before the runtime is released, then written from Go; a stale `ctx`
  kept in module scope throws on any later `ctx.res` call. `ctx.res.file` streams
  from the `fs.FS` after release.
- `AroundRun` wraps each page request on the borrowed runtime (the hosted
  wrapper can arm its hook deadline there); returning an error aborts the request
  with an error response. When `AroundRun` is set, the host owns the deadline and
  `Config.Timeout` is ignored. When it is nil, `Config.Timeout` (0 = none)
  interrupts the runtime after that duration, and request-context cancellation
  (client disconnect) also interrupts it; the interrupt is cleared afterwards.
- `Config.Scheme` optionally reports the external scheme behind a
  TLS-terminating proxy. When it returns `"https"`, cookies default to `Secure`
  and `ctx.req.url.origin`/`href` use `https`; nil preserves `e.IsTLS()`.
- Per-runtime instantiated exports/functions are cached on the runtime itself:
  `globalThis.__pagesRuntimeCache` is a non-enumerable, non-writable,
  non-configurable data property holding a Go-backed object readable by tenant
  JS. It exposes nothing but that runtime's own instantiated module/template
  instances (keyed by file path + content hash), plus that runtime's existing
  hook globals; a plain hook sees no new enumerable globals. The cache belongs to
  the runtime, so overflow one-off runtimes are collected with it. A table
  generation number drops the whole per-runtime cache on the runtime's next use
  after a rebuild (`Reload`).

### Router order

`pages` binds a root router middleware from `app.OnServe()` (default priority),
so it runs after PocketBase's built-in root middlewares (activity logger, panic
recover, rate limit, `loadAuthToken`, security headers, body limit, CORS) and
before any route action. It skips `/api` and `/_` paths, then serves matched
`pb_pages` pages/endpoints and static files. Unmatched URLs call `e.Next()`, so
they reach PocketBase's routes, the `pb_public` static route, and finally the
`pb_public`/PocketBase 404. A page wins over a `pb_public` file at the same path.
For a GET/HEAD whose fallthrough is a 404 and no response was written, `+404.ets`
(or `.ejs`) renders inside the root layout. `/api/*` and `/_/*` are never seen by
`pages`.

## Folder conventions

```
myapp/
  pb_data/
  pb_pages/
    +layout.ets
    +middleware.ts
    +error.ets        # optional, top-level only
    +404.ets          # optional, top-level only
    index.ets         # /
    about.ts          # code for about.ets
    about.ets         # /about
    products/
      +layout.ets
      +middleware.ts
      -notes/         # ignored
      _private/       # partials, modules, assets for include/resolve
      [id].ts         # code for [id].ets (or endpoint if no template)
      [id].ets        # /products/123 with params.id
    (marketing)/      # group: adds no URL segment
      pricing.ets     # /pricing
    feeds/
      latest.ts       # endpoint /feeds/latest
    assets/
      app.css         # /assets/app.css (static)
    .well-known/
      security.txt    # /… served static
```

| Name | Meaning |
|---|---|
| `+layout.ets` / `.ejs` | one layout per folder; wraps pages below it with `slot()` |
| `+middleware.ts` / `.js` | one `(ctx, next)` middleware per folder; root first |
| `+error.ets`/`.ejs`, `+404.ets`/`.ejs` | top-level only; rendered inside the root layout |
| `+config.ts`, `+layout.tsx`, `+error.tsx`, any other `+` | startup error |
| `_private/` | partials (`include`), modules (`ctx.resolve`, `require`), raw files; never routed |
| other `_...`, `-...`, `.*` | ignored |
| `node_modules/` | never routed or served; packages are `require`-able |
| top-level `.well-known/` | exception to dot-ignore for its own name; hidden-name rules still apply inside it |

**Static files are public.** Every served file in `pb_pages` that is not in
`_private/` is reachable by anyone, whatever `+middleware.ts` files exist:
middleware does not run for static files. To protect a download, put the file
under `_private/` and send it from an endpoint with `ctx.res.file('_private/...')`.
Code/template extensions are matched case-insensitively and are never served
static (`.TS`, `.ETS`, `.EJS`, `.MD`, `.TSX`, `.JSX`, including `.d.ts`); hidden
names (`_`, `-`, `+`, `.`) are never served even inside `.well-known/`;
`package.json`, `package-lock.json`, other lockfiles, `tsconfig.json` and
backup-looking files (`*.bak`, `*~`, `*.orig`, `*.swp`) at any level are not
served. Small static files are served from the bytes hashed at build time;
large files (over 256 KiB) are streamed and hashed without staying in memory,
and a size/mtime mismatch at request time triggers a reload or refuses rather
than mixing old headers with new bytes. The watcher polls once a second,
comparing size and mtime before re-hashing changed files.

Pages are `.ets` (TypeScript inside EJS tags, types stripped), `.ejs` (same tags,
plain JavaScript) and `.md` (EJS tags run as plain JS, then GitHub-flavoured
Markdown via goldmark: tables, strikethrough, task lists, autolinks; YAML front
matter at the top becomes `ctx.meta`). A `.ts` file beside a template of the same
name is that page's code; any other `.ts` is an endpoint at its own URL. `.js`
(and every other file, `.json` included) is a static file served as-is. `.d.ts`
is ignored. Route matching is case-sensitive, treats trailing slash the same,
omits `(group)` folders, captures `[name]` whole segments as strings, and picks
the most specific match (literal segment beats `[param]` at the first difference).
Two files claiming the same canonical route shape (including `[a]` vs `[b]`,
page vs static, endpoint vs page) are a startup error.

## Templates (`ets`/`ejs`)

Standard EJS tags: `<% code %>`, `<%= expr %>` (escapes `& < > " '` to
`&amp; &lt; &gt; &#34; &#39;`, prints `null`/`undefined` as empty),
`<%- expr %>` (raw), `<%# comment %>`; `<%%` outputs a literal `<%`; `-%>`
removes one following newline; `<%_` / `_%>` trim horizontal whitespace before /
after the tag on its line; `<script server …> code </script>` is `<% code %>`.

In scope: `ctx`, `data`, `params`, `include(name, locals?)`, `slot`, `asset`,
`meta`, `require`, and `locals` (plus each locals key as a top-level variable in
partials). Includes are looked up in `_private/` from the current template's
folder up to `pb_pages/` (leading `/` uses the root `_private/`, or an explicit
path containing `_private`); extensions `.ets`, `.ejs`, `.md` (then refused
`.jsx`/`.tsx`) are tried; more than 32 levels deep is an error.

Layouts are all `+layout.*` from `pb_pages/` down to the route folder, applied
innermost first; `slot()` (or bare `<%- slot %>`) prints the inner content.
`slot(name, fn)` captures a named slot; `slot(name)` reads it (`''` if unset);
outer layouts can wrap an inner definition because `slot(name)` inside the new
definition sees the previous content.

Markdown `#` headings get ids: lowercased, characters other than `a-z 0-9 - _`
and space removed, spaces turned into `-`. Relative image paths go through
`ctx.asset`. `<%= %>` output is HTML-escaped and spliced into the rendered HTML
after Markdown, so request data can never become Markdown or HTML; `<%- %>` is
the raw escape hatch that goes into the Markdown source. Dangerous URL schemes
(`javascript:`, `vbscript:`, `data:` except image `data:image/` for images) are
refused in links/images rendered by goldmark. Front-matter keys are passed to
`ctx.meta(key, value)` as defaults: values set later in middleware/handlers win,
and an included Markdown partial's front matter never touches the page's meta.
Each request gets its own copy of front-matter data. Layouts wrap Markdown pages
like any other page.

## Page code, endpoints and middleware

Page code and endpoints are CommonJS `.ts` files (ESM `export default` is also
normalized). Exports: `load`, `get`, `post`, `put`, `patch`, `delete`. `load`
runs first for every method; then the matching method handler if present; a
returned object is shallow-assigned (`Object.assign`) into `ctx.data`; then the
page renders. Pages render for any method when a handler is absent. A handler or
middleware can send the response through `ctx.res` and later steps are skipped.

An endpoint (`.ts` with no template of the same name) must send a response;
returning without one is a 500. A method without a handler answers 405 with an
`Allow` header listing its handlers (`GET, POST, ...`; `HEAD` uses `get` when
present). Endpoint errors are JSON `{ "status": N, "message": "..." }` unless the
request's `Accept` puts HTML first, in which case `+error` renders when present.

Middleware files export `(ctx, next)`. Root runs first down to the route folder
(groups included). Returning without calling `next()` and without sending a
response is a 500 naming the middleware file in dev mode. Responses sent early
short-circuit later middleware/handlers/templates.

Errors: thrown/`ctx.httpError(status, message)` becomes a 500 (or that status).
Dev mode (`app.IsDev()`): detailed HTML error page with message, file/line and
stack trimmed to `pb_pages` paths. Outside dev mode every error path (runtime
template errors, async/OUT-feature refusals at request time, handler throws,
interrupts, panics) answers exactly like a generic error: the app's `+error`
page if present, with `ctx.error = {status, message}` carrying only the status
and a generic message (`Something went wrong` for 500s), or otherwise the plain
generic 500 page (endpoint errors stay JSON by `Accept`). No file names, line
numbers, source excerpts, stack traces or internal messages reach a visitor
outside dev mode. The full detail (file, line, message, JS stack for a throw) is
logged exactly once at error level with structured fields `status`, `method`,
`path`, `route_file`, `file`, `line`, `message`, `stack` and `error` through
`Config.Logger` / `app.Logger()`.
`+404` renders for GET/HEAD fallthrough 404s only, after the root middleware,
inside the root layout, with status 404 (the template can still call
`ctx.res.status(...)`).

## The `ctx` object

| Member | |
|---|---|
| `ctx.app` | `$app` from the jsvm bindings (records, collections, settings) |
| `ctx.req.method`, `.url` | `{ href, origin, pathname, search }`; `origin`/`href` use `Config.Scheme` when set |
| `ctx.req.query(name)` / `{all:true}` / `()` | first string / array / all first values object |
| `ctx.req.header(name)` | request header or `''` |
| `ctx.req.cookie(name, {json})`, `.cookies()` | percent-decoded string/JSON or `undefined`; all cookies object |
| `ctx.req.body()` | JSON object or form fields (repeated names -> arrays); cached; malformed bodies throw a 400 `ctx.httpError`-style error and rethrow the same error on a second call |
| `ctx.req.files(name)` | array of PocketBase `*filesystem.File` uploads |
| `ctx.req.ip`, `.event` | PocketBase `RealIP()` and the `RequestEvent` |
| `ctx.res.status(code)` | default response status (100-999, otherwise throws); returns `ctx.res` |
| `ctx.res.header(name[, value])` | set header (returns res) or read it back (`''` absent) |
| `ctx.res.cookie(name, value, opts?)`, `.clearCookie(name, opts?)` | percent-encoded cookie; default `path=/`, `HttpOnly`, `SameSite=Lax`, `Secure` on TLS |
| `ctx.res.redirect(location, {status=302}\|status)` | 3xx redirect (flash option is refused) |
| `ctx.res.json(data)` / `json(status, data)` | JSON response |
| `ctx.res.text(text)` / `text(status, text)` | plain text |
| `ctx.res.html(html)` / `html(status, html)` | HTML as-is, no layouts |
| `ctx.res.file(path)` | stream a non-source file relative to `pb_pages`; rejects `..`, NUL, backslash, absolute paths, code/template sources (`.ts`, `.js`, `.ets`, `.ejs`, `.md`, `+` files); `_private/` data files are allowed by explicit path; symlink confinement is the host `fs.FS`'s job |
| `ctx.res.layout(false)` | disable layouts for this page; returns `ctx.res` |
| `ctx.res.sent` | `true` once a response was sent |
| `ctx.data` | plain object shared by middleware, handlers and templates (`data` shortcut) |
| `ctx.params` | route params `[name]` as strings (`params` shortcut) |
| `ctx.route` | `{ path, name, file }` of the matched route |
| `ctx.meta(key, value?)` | per-request metadata (`meta` shortcut); front matter fills it |
| `ctx.asset(path)` | fingerprinted URL for a static file (`asset` shortcut) |
| `ctx.env(name)` | environment variable or `''` |
| `ctx.log.debug/info/warn/error(...)` | app logger; debug only in dev |
| `ctx.include(name, locals?)` | render a `_private/` partial from JS (route folder lookup) |
| `ctx.resolve(name, {mode})` | load `_private/` module (`require` default), or `raw`/`script`/`style` text |
| `ctx.httpError(status, message)` | error to throw with a specific status |
| `ctx.auth` | read-only PocketBase record from the `Authorization` header, or `null` |
| `ctx.store(name, value?)` | app in-memory store (`$app.store()`); values are JSON round-tripped, functions/cycles throw |
| `ctx.dev` | `app.IsDev()` |
| `ctx.error` | `{ status, message }` in `+error`/`+404` |
| `ctx.flash`, `ctx.session`, `ctx.realtime`, `ctx.datastar`, `ctx.pb()` | refused with a clear error (see COMPATIBILITY) |

`include(name, locals)` inside templates looks up relative to the current
template; `ctx.include` uses the route's folder. `ctx.resolve` always starts at
the route's folder. `require()` resolves relative paths from the calling file,
bare names from nearest `_private/` walking up from the calling file, then
`pb_pages/node_modules`, then the runtime's usual hook `require` paths.

## Synchronous-only

This platform runs pages synchronously on the hook runtimes. At build time,
the esbuild output for the app's own files (page code, endpoints, middleware,
`_private/` modules, templates) is parsed with goja's parser and its AST is
walked for async functions/arrows/methods, async generators, `await` and
`for await`; those are refused with an error containing:

```
pages are synchronous on this platform
```

`New` returns a `*BuildError` (and `Reload` keeps the old table and logs) naming
the file and the source-mapped line. Files under `node_modules/` are not checked,
because libraries legitimately contain async functions that pages never call.

At request time, a thenable returned by `load`, a handler, middleware or
`next()`, or printed by a template, is refused the same way. What is **not**
caught: a Promise created and consumed entirely inside synchronous tenant code
that is not returned or printed, such as `Promise.resolve().then(...)`, or a
library call whose Promise result is ignored. Goja exposes no pending-job or
promise-reaction hook (and pages does not patch `Promise.prototype.then`), so
goja drains those microtasks when the top-level program returns; they are
neither refused nor reported. Async/await syntax and returned/printed thenables
are enforced; fire-and-forget Promise side effects are not.

## Complete small example

```
pb_pages/
  +layout.ets
  +error.ets
  +404.ets
  +middleware.ts
  _private/
    format.ts
    nav.ets
  index.ets
  about.ts
  about.ets
  products/
    _private/
      queries.ts
    +layout.ets
    [id].ets
    [id].ts
  feeds/latest.ts
  assets/app.css
```

```ets
<!-- pb_pages/+layout.ets -->
<!doctype html>
<html>
  <head><title><%- slot('title') || 'My app' %></title></head>
  <body><%- include('nav') %><%- slot() %></body>
</html>
```

```ets
<!-- pb_pages/_private/nav.ets -->
<nav><a href="/">Home</a> <a href="/about">About</a></nav>
```

```ts
// pb_pages/+middleware.ts
const sum = (a: number, b: number): number => a + b
module.exports = (ctx, next) => {
  ctx.data.section = 'public'
  return next()
}
```

```ets
<!-- pb_pages/index.ets -->
<% slot('title', () => { %>Home<% }) %>
<%= include('nav') %>
<h1>Hello, <%= data.name ?? 'world' %></h1>
<p><%= ctx.req.url.pathname %> | <%= ctx.env('APP_NAME') || 'app' %></p>
```

```ts
// pb_pages/about.ts
module.exports = {
  load(ctx: any) {
    ctx.meta('title', 'About')
    return { name: 'About us' }
  },
}
```

```ets
<!-- pb_pages/about.ets -->
<h1><%= data.name %></h1>
```

```ets
<!-- pb_pages/products/+layout.ets -->
<% slot('title', () => { %>Product <%- slot('title') %><% }) %>
<main><%- slot() %></main>
```

```ts
// pb_pages/products/[id].ts
const { findProduct } = require('./_private/queries')
module.exports = {
  load(ctx: any) {
    const product = findProduct(ctx, ctx.params.id)
    if (!product) throw ctx.httpError(404, 'No such product')
    return { product }
  },
}
```

```ets
<!-- pb_pages/products/[id].ets -->
<% slot('title', () => { %><%= data.product.name %><% }) %>
<h1><%= data.product.name %></h1>
```

```ts
// pb_pages/products/_private/queries.ts
export const findProduct = (ctx: any, id: string) => ({ id, name: 'Item ' + id })
```

```ts
// pb_pages/feeds/latest.ts
module.exports = {
  get(ctx) {
    return ctx.res.json([{ id: 1 }])
  },
}
```

```css
/* pb_pages/assets/app.css */
body { font-family: sans-serif; }
```

Use the stylesheet with `<link rel="stylesheet" href="<%- asset('/assets/app.css') %>">`.
