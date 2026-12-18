# Pages compatibility and resolved ambiguities

This package implements the synchronous subset of PocketOne's `pb_pages`
behaviour, using only the documentation copied for kokimoki issue 246 (Slice 3,
ADR-0031). No PocketOne source code or tests were consulted.

## OUT features and how they are refused

| Feature | Refusal |
|---|---|
| `.tsx` / `.jsx` templates and components (pages, layouts, `+error`, `+404`, `_private/`) | Startup error: `pages: TSX/JSX templates are not supported on this platform (<file>)` (from `New` / `Reload`). |
| `+config.ts` / `+config.js` and plugins (built-in `auth`, `realtime`, `datastar`, custom plugin factories, `debug: true`) | Startup error: `pages: +config.ts and plugins are not supported on this platform (<file>)`. |
| Realtime (`ctx.realtime`, `realtime` plugin) | Via `+config.ts` startup error; directly, `ctx.realtime` access throws `pages: ctx.realtime (realtime plugin) is not supported on this platform`. |
| Flash messages (`ctx.flash()`, `ctx.res.redirect(loc, { flash })`) | Request error naming flash: `pages: flash messages ... are not supported on this platform`. |
| Cookie-session auth helpers (`ctx.session`, `auth` plugin, `pb_auth` cookie) | Via `+config.ts` startup error; directly, `ctx.session` access throws `pages: ctx.session (cookie-session auth helpers) is not supported on this platform`. `ctx.auth` from PocketBase's `Authorization` header is implemented read-only. |
| `ctx.pb()` JS SDK client | Calling `ctx.pb()` throws `pages: ctx.pb() (the JS SDK client) is not supported on this platform`. `ctx.store` is implemented (not plugin-backed). |
| Server-sent events / streaming (`ctx.res.sse()`) | Calling it throws `pages: ctx.res.sse() (server-sent events/streaming) is not supported on this platform`; pages are synchronous and responses are buffered (except `ctx.res.file` which streams from the FS). |
| Datastar plugin (`ctx.datastar`) | `+config.ts` refused; direct access throws `pages: ctx.datastar (Datastar plugin) is not supported on this platform`. |
| Async / await / Promises (`async` handlers, middleware, modules; `await` in EJS/Markdown; returned thenables; printing a Promise) | Refused with an error containing `pages are synchronous on this platform`. Code/template source is scanned when the table is built (`New`/`Reload` build errors naming file and line; words in strings/comments/property access like `.async` are ignored); returned/printed thenables are refused at request time. |
| `ctx.pagesDir` absolute path | Returns `""` (the package only sees the host's `fs.FS`; there is no reliable path). |
| Type generation (`types.d.ts`, `tsconfig.json`), `sites`, starter kits, Plugins | Not part of this slice (`+config.ts`/TSX are refused as above). |

Asset fingerprinting (`ctx.asset`/`asset()`), `ctx.store` and `ctx.auth` (read-only
from `Authorization`) are implemented.

## Ambiguities resolved (each pinned by a test)

1. **Template delimiter spelling.** The copied Markdown had `<%%` in snippets
   (from its own docs EJS preprocessing). Per the task specification templates
   use standard EJS single-percent tags `<% %>`, `<%= %>`, `<%- %>`, `<%# %>`;
   `<%%` emits a literal `<%`, so `<%%%` emits `<%%`. `<script server>` blocks
   are accepted both as `<script server>` and `<script server<%- '>' %>`.
   Test: `TestPlainEJSThroughExecutors`, `TestWhitespaceControlsAndServerScript`.
2. **Whitespace control.** `-%>` removes one following `\r?\n`; `<%_` trims
   trailing spaces/tabs before the tag on its line; `_%>` trims spaces/tabs after
   the tag on its line. Test: `TestWhitespaceControlsAndServerScript`.
3. **Groups.** A folder is a group only when its name starts `(` and ends `)` and
   is longer than 2 characters. Groups add no URL segment to pages, endpoints or
   static files, but `ctx.route.file` and internal include/resolve/require
   lookup keep the real folder path. Test: `TestRouteTableBasics`,
   `TestWellKnownServedAndGroupLayoutMiddleware`.
4. **Trailing slash and matching.** A route matches with or without trailing
   slash(es) by trimming trailing slashes; no redirects. Matching is
   case-sensitive; internal empty segments do not match. Test:
   `TestParamsQueryAndRoute`.
5. **Specificity and ties.** Segment lists are compared left-to-right; a literal
   segment beats `[param]` at the first difference. Two routes with the same
   canonical shape (each position literal/param, param names ignored) are a
   startup conflict, as are a page vs static file and endpoint vs page with the
   same shape. Static literal vs a param route is not a conflict; the literal
   wins for that URL. Test: `TestParamsQueryAndRoute`,
   `TestRouteTableStartupErrors`.
6. **Static files named `index`.** Unlike page templates, static filenames are
   never treated as folder index; `docs/index` is served at `/docs/index`.
   Test: `TestStaticFileNamedIndexAndGroupStaticURL`.
7. **Static files and middleware.** Static files are served directly (GET/HEAD
   only) and page `+middleware.ts` does not run for them. Non-GET/HEAD static
   requests fall through to the app. Test: `TestStaticServingAndIgnoredNames`.
8. **Page vs `pb_public`.** The docs are silent for a same-path collision; a page
   / endpoint wins over `pb_public` because Pages intercepts matched routes
   before the fallthrough route. Test: `TestPublicFallthroughAndPageWins`.
9. **`node_modules` and `.well-known`.** `pb_pages/node_modules` is never routed
   or statically served, but is available to `require`. Everything under a
   top-level `.well-known/` is served as static, including names with special
   prefixes. Only top-level `api/` is a startup error; nested `x/api/` is a
   normal folder. Test: `TestRouteTableBasics`, `TestWellKnownServedAndGroupLayoutMiddleware`.
10. **Framework file rules.** One layout per folder (`.ets` or `.ejs`), one
    middleware per folder (`.ts` or `.js`); duplicates are startup errors;
    `+layout.md` and unknown `+` names/extensions are errors; `+error`/`+404`
    are only allowed at the root; `+config.*` always refuses as an OUT feature.
    Test: `TestRouteTableStartupErrors`, `TestOutFeaturesRefused`.
11. **`+error` and `+404`.** Both render inside the root layout only. `+error`
    renders `ctx.error = {status, message}` for every `ctx.httpError` and for
    non-dev 500s; in dev mode 500s use the built-in detailed page (httpError
    still uses `+error`). `+404` runs only the root middleware, only for GET/HEAD
    fallthrough 404s (never `/api`/`/_`), defaults to status 404 which the
    template can change via `ctx.res.status()`, and also receives `ctx.error`
    `{status:404, message:"Not found"}`. Test: `TestCustomErrorAnd404Pages`.
12. **Page code/endpoint loading.** `load` runs first for pages and endpoints;
    returned objects are `Object.assign`ed into `ctx.data`. Endpoint handlers
    must send a response (even after returning an object) or 500. Page handlers
    may return data and still render. ESM `export default` is normalized to
    CommonJS exports. Test: `TestPageCodeLoadAndHandlers`,
    `TestEndpointsAnd405`, `TestTypeScriptStrippedNotChecked`.
13. **Endpoints: methods and 405.** Exported methods are lowercase `get`, `post`,
    `put`, `patch`, `delete`; `Allow` lists their uppercase names in that fixed
    order and excludes `load`. `HEAD` is treated as `GET` when `get` exists.
    405 errors are JSON by default / HTML error page when HTML is preferred and
    the `Allow` header is preserved. Test: `TestEndpointsAnd405`.
14. **Accept negotiation.** Media ranges are sorted by `q` (ties keep order);
    the highest-q type being `text/html`, `application/xhtml+xml` or `text/html*`
    counts as “HTML first”. No/other Accept means JSON for endpoint errors.
    Test: `TestCustomErrorAnd404Pages`.
15. **Error pages and detail visibility.** In dev mode (`app.IsDev()`) responses
    keep full details (message, file, line, trimmed stack). Outside dev mode every
    error path (runtime template/compile errors, request-time async and OUT
    refusals, handler throws, interrupts, panics) is generic: `+error` renders
    with `ctx.error = {status, message}` containing only the status and a generic
    message (`Something went wrong` for 500s), otherwise the plain generic 500
    result (JSON `{"status":500,"message":"Something went wrong"}` for endpoints
    unless HTML is preferred); `ctx.httpError` 4xx status/message is preserved.
    The full detail (file, line, message, and JS stack for a throw) is logged
    exactly once at error level with structured `method`, `path`, `route_file`,
    `file`, `line`, `message`, `stack` and `error` fields. Template/TypeScript
    syntax errors and compile-time async are build errors (see item 33) that name
    the file and line; runtime template errors map output lines through the
    esbuild source map to template lines. Test:
    `TestTemplateErrorNamesFileAndLine`, `TestRuntimeTemplateErrorLine`,
    `TestNonDevErrorsHideDetailsAndLogFullDetail`,
    `TestDevModeStillShowsFullDetails`, `TestNonDevInterruptAndPanicHideDetails`.
16. **`ctx.req.body()`.** Parses JSON, urlencoded and multipart form data; form
    values stay strings, repeated names become arrays, unsupported/empty bodies
    become `{}`. Body is cached for the request. Test:
    `TestRoundTripFormAndMultipartFiles`.
17. **Cookies.** Response non-string cookie values are `JSON.stringify`d and
    percent-encoded (`encodeURIComponent`, RFC 3986 unreserved set); request
    cookie values are percent-decoded; `{json:true}` parses JSON and returns
    `undefined` on absent/invalid JSON. Defaults: `path=/`, `HttpOnly`,
    `SameSite=Lax`, `Secure` on TLS. `clearCookie` emits value `""`, `MaxAge=-1`
    and an epoch expiry while keeping requested path/domain. Test:
    `TestResCookiesAndReqCookies`, `TestResSentAndClearCookie`.
18. **Response status chaining.** `ctx.res.status(code)` sets a default status
    used by a later `res.json/html/text` call without an explicit status
    argument; a status argument to those methods overrides it. `res.header(name)`
    returns `""` when absent. Test: `TestCtxResMethods`, `TestResSentAndClearCookie`.
19. **`ctx.res.file`.** The path is relative to `pb_pages` (not the current file),
    may not escape the `fs.FS`, and streams only after the runtime is released.
    Private files inside `pb_pages` are not blocked from explicit `res.file`
    because the docs only say it sends a file from `pb_pages`; automatic routing
    never serves them. Test: `TestCtxResMethods`, `TestPathConfinement`.
20. **`ctx.include` vs template `include`.** Template `include` starts at the
    current template's folder; `ctx.include` starts at the route's folder. A
    leading `/` uses `pb_pages/_private/<name>` unless the path contains an
    explicit `_private` segment (`/blog/_private/sidebar`). Include extension
    order is exact, then `.ets`, `.ejs`, `.md`, then refused `.jsx`/`.tsx`. More
    than 32 nested includes is an error. Test:
    `TestIncludesNearestFirstAndLocals`, `TestIncludeDepthLimit`.
21. **`ctx.resolve`.** Always starts at the route's folder (even when called from
    a layout/partial), then parents; leading `/` behaves like include. Extension
    order is exact, `.js`, `.ts`, `.json`. Modes: `require` (module exports),
    `raw` (text), `script` wraps as `<script>text</script>`, `style` wraps as
    `<style>text</style>` with no added newlines. Unknown modes are 500 errors.
    Test: `TestRequireAndResolve`, `TestReqURLQueryAllHeadersIPEventAndCtxHelpers`.
22. **`require` and module cache.** Relative paths resolve from the calling file;
    bare names search nearest `_private/` walking up from the calling file, then
    `pb_pages/node_modules` (package.json `main`, then `.js/.ts/.json` and
    `index.*`), then the VM's global hook `require`. `.ts` is stripped, `.js`
    plain, `.json` parsed. Modules/exports/functions are cached per runtime by
    content hash (so module state persists across requests on the same pooled
    runtime, but never leaks across runtimes/globals); node_modules lazy compiles
    are cached globally by path+content hash. Test:
    `TestRequireAndResolve`, `TestRequireNodeModulesInPages`,
    `TestCompiledProgramCacheOnePerFileAcrossRuntimes`.
23. **`ctx.meta`.** `meta(key, value)` sets, `meta(key)` reads (`undefined` when
    unset), and an undocumented `meta()` with no args returns an object of all
    values (convenience). Front matter fills it before middleware runs. Test:
    `TestCtxEnvLogMetaStoreApp`, `TestMarkdownFrontMatterYAMLTypes`.
24. **Markdown.** Goldmark with GFM (tables, strikethrough, task lists,
    autolinks) and raw HTML enabled. Heading ids use the documented slug rule
    with ASCII digits only; duplicates are not deduplicated. Front matter is
    recognised only when `---` is the first line and closes with `---`/`...`;
    YAML scalars/lists/maps are converted to JS values. Relative image
    destinations are rewritten with `ctx.asset`; links are untouched. Markdown
    partials apply front matter too (side effect on `ctx.meta`). Test:
    `TestMarkdownGFMFrontMatterAndLayout`, `TestMarkdownPartialAndPlainJSOnly`,
    `TestMarkdownFrontMatterYAMLTypes`, `TestMarkdownAutolinkAndCtxHttpErrorPage`.
25. **`ctx.store`.** Uses PocketBase's `app.Store()` directly with the given key
    (unprefixed) so it is the same in-memory store as `$app.store()`. Test:
    `TestCtxEnvLogMetaStoreApp`.
26. **`ctx.auth`.** Read-only accessor returning `e.Auth` populated by
    PocketBase's default `loadAuthToken` middleware from the `Authorization`
    header; cookie auth is OUT. Test: `TestAuthRecordFromAuthorizationHeader`.
27. **`ctx.log`.** Variadic arguments are stringified (objects via
    `JSON.stringify`, errors via `message`) and joined with spaces; `debug` is
    emitted only when `app.IsDev()`. Test: `TestCtxEnvLogMetaStoreApp`.
28. **Static headers and fingerprints.** `ETag` is the quoted full SHA-256 hex;
    matching `If-None-Match` (including `*` and `W/`) gives 304. Fingerprint URLs
    insert the first 12 hex chars before the extension and serve with
    `Cache-Control: public, max-age=31536000, immutable`; a mismatched old hash
    is simply not a route (404). Test: `TestStaticServingAndIgnoredNames`,
    `TestAssetFingerprintAndServing`.
29. **Reload/watch.** `Reload()` rebuilds in place, returns errors and keeps
    serving the old table on failure; watcher is polling (200ms) and off unless
    `Config.Watch` is true; its signature ignores `node_modules`. Stale runtime
    cache entries are pruned by current content hashes on successful reload.
    Test: `TestReloadPicksUpAddedChangedRemoved`, `TestWatcherReloads`.
30. **Router order.** Pages binds a root router middleware on `OnServe` (default
    priority), after PocketBase's built-in root middlewares and before route
    actions; it skips `/api` and `/_`, matches pages before `pb_public`/PocketBase
    routes, and otherwise calls `Next()`. `/api/health` is unaffected and a
    `pb_public` file is served when no page matches. Test:
    `TestPublicFallthroughAndPageWins`, `TestNoPagesBehavesAsBefore`,
    `TestCustomErrorAnd404Pages`.
31. **Program/export cache.** Every template and code file is compiled once into
    a shared `*goja.Program` during table build; instantiated
    functions/exports are cached per runtime keyed by content hash in a weakly
    keyed Go map, pruned on reload. No globals are added. Test:
    `TestCompiledProgramCacheOnePerFileAcrossRuntimes`,
    `TestRuntimeHygieneNoNewGlobals`, `TestConcurrencyOverflowRuntimes`.
32. **Non-dev error sanitization and logging.** Outside dev mode no error path
    leaks file names, line numbers, source excerpts, stack traces or internal
    messages to the HTTP response; handlers, templates, interrupts, panics,
    request-time async/OUT refusals and AroundRun failures all go through the
    same generic `+error`/plain-500 path (endpoint errors JSON by Accept). The
    single error-level log record carries the request context and full details.
    Test: `TestNonDevErrorsHideDetailsAndLogFullDetail`,
    `TestNonDevInterruptAndPanicHideDetails`, `TestAsyncRuntimeRefused`,
    `TestOutFeaturesRefused`.

33. **Build errors are collected and returned at once.** `New` returns a
    `*BuildError` (exported `Problems []error`, newline-joined `Error()`,
    `Unwrap() []error`) for every problem found while building the table: `api/`
    folder, conflicts, OUT features, template/TypeScript syntax errors and
    async detected at compile time. Every problem names its file and line (folders
    use `line 1`). `Reload` keeps serving the previous table and logs the joined
    error at error level. Request-time evaluation only sees runtime errors. Test:
    `TestBuildErrorCollectsAllProblemsWithFileAndLine`,
    `TestReloadBuildErrorKeepsOldTableAndLogs`, `TestAsyncCompileTimeRefused`,
    `TestTemplateErrorNamesFileAndLine`, `TestOutFeaturesRefused`.
