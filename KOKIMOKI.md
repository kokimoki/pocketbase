# kokimoki/pocketbase

This repository is kokimoki's copy of [PocketBase](https://pocketbase.io). It is upstream's
source tree plus a small number of patches. It is not a different product, and it is not
affiliated with or endorsed by the PocketBase project.

Upstream lives at `https://ganigeorgiev.com/git/pocketbase/pocketbase`
(module `ganigeorgiev.com/pocketbase/pocketbase`; releases up to v0.40.6 were published as
`github.com/pocketbase/pocketbase`). PocketBase is MIT licensed; `LICENSE.md` is upstream's and
stays as it is.

## What is here

- One branch per PocketBase minor line that kokimoki runs: `kokimoki/0.43`, `kokimoki/0.40`.
  Each starts at an upstream release tag.
- On top of the upstream release: this file, a notice in `README.md`, the CI workflow, and
  patches. Upstream's own release workflow is removed, because it would publish from this
  repository.
- Tags are `v<upstream version>-kokimoki.<n>`, for example `v0.43.1-kokimoki.1`. The module path
  is upstream's and is not changed, so a Go module uses a line through a `replace` directive.

## Patches

A patch is one commit with its own test, marked `// kokimoki: <issue>` where it changes
upstream code. A patch is accepted only if it is one of:

- a security fix,
- a bug fix,
- a small extension point that code outside the tree needs.

A patch stays minimal and backward-compatible, and is proposed upstream. When upstream ships its
own fix, the patch is dropped. Product and hosting logic does not go into this tree.

At a base tag (`-kokimoki.1`) a branch carries no patches.

## Patches on this branch

- `plugins/jsvm`: `jsvm.Config.OnExecutors` lets another Go package run code on the hook
  runtimes, with the same bindings and `OnInit`, also when an app has no hook files. An extension
  point for packages outside this tree. Proposed upstream: not yet. Since `v0.43.1-kokimoki.2`.

## Our packages

kokimoki's own code lives in the nested module `kokimoki/`
(`github.com/kokimoki/pocketbase/kokimoki`), tagged `kokimoki/vX.Y.Z`. It
imports the PocketBase module above through a `replace` to `../` and does not
change upstream's tree. `background` adds `$background.run(fn, data)` on the
JSVM hook runtimes so a hook can start work on an executor that outlives the
hook, with a concurrency cap and a maximum lifetime; calls are not durable and
are interrupted on app shutdown.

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
2. For a patch release on an existing line, rebase that line's patches onto the new tag. For a
   new minor line, create `kokimoki/<line>` at the tag and reapply the patches that still apply.
3. Run `go test ./...` and `go vet -structtag=false ./...`; every upstream test passes
   unmodified. The `structtag` check is off because one upstream test fixture tags an
   unexported field on purpose.
4. Tag `v<upstream version>-kokimoki.1`.
