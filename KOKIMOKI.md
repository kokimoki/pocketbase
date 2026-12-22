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
- On top of the upstream release: this file, our own `README.md`, the CI workflow, and
  patches. Our packages live on `kokimoki/0.43`. Upstream's own release workflow is removed, because it would publish from this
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

- Backport of the upstream v0.43.2/v0.43.3 fix for the security issue related to improper files handling (#8384).
- `plugins/jsvm` (#497): the hook runtime pool can grow from `HooksPoolSize` up to `HooksPoolMaxSize` reusable runtimes and drops idle extras after `HooksPoolIdleTimeout` (default 60 s) on a single timer, with no timer at base size or in the default fixed configuration; an expired free extra is reused before building a new one, new runtimes are built outside the pool lock under a max-size reservation, and `Config.OnPoolStats` gives an embedding package a cheap getter for the live pooled and busy runtime counts. With pool size 1 and 8 parallel callers each requiring a ~20 KB module, `BenchmarkPoolConcurrentRequire` improves from 18473 ns/op, 18137 B/op, 30 allocs/op (max=0) to 3296 ns/op, 1411 B/op, 17 allocs/op (max=8).
- `apis/realtime.go` + `tools/subscriptions` (#518): `DefaultClient.HasSubscriptionPrefix` checks the broadcast prefixes under the client read lock without allocating, and `realtimeBroadcastRecord` skips clients that have no matching subscription. With 0, 2,500 and 10,000 idle clients each subscribed to an unrelated collection, `BenchmarkRealtimeBroadcastIdleClients` improves from 193066 ns/op, 10978 B/op, 246 allocs/op (0 clients); 2160353 ns/op, 1068972 B/op, 32833 allocs/op (2,500); 8485399 ns/op, 4212649 B/op, 130539 allocs/op (10,000) to 248693 ns/op, 11171 B/op, 248 allocs/op (0); 726912 ns/op, 56564 B/op, 332 allocs/op (2,500); 1788130 ns/op, 189383 B/op, 532 allocs/op (10,000).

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
