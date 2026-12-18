# kokimoki PocketBase

kokimoki's distribution of [PocketBase](https://pocketbase.io), the open source backend in a
single file: a SQLite database with realtime subscriptions, authentication, file storage, an
admin dashboard and a JavaScript hook engine.

It is PocketBase's source with a few additions of our own, kept on the PocketBase lines that
[kokimoki](https://kokimoki.app) hosts. It is built on PocketBase by Gani Georgiev and
contributors, and is not affiliated with or endorsed by the PocketBase project. The original
lives at <https://ganigeorgiev.com/pocketbase/pocketbase>, and its documentation at
<https://pocketbase.io/docs> applies here unchanged.

## What it adds

- **Background work.** `$background.run(fn, data)` lets a hook start work that keeps running
  after the hook has answered, with a cap on how many run at once, a bounded wait queue and a
  maximum lifetime. See [`kokimoki/README.md`](kokimoki/README.md).
- **Built-in pages.** A host-supplied `pb_pages` folder serves ETS/EJS/Markdown pages,
  layouts, includes, `.ts` page code and endpoints, middleware, error/404 pages and static
  files on the JSVM hook runtimes, synchronously and without a build step. See
  [`kokimoki/pages/README.md`](kokimoki/pages/README.md).
- **Security fixes on older lines.** Upstream patches its newest minor line. We keep the lines
  listed below patched for as long as we run them.

## Lines

| Branch | Based on | State |
|---|---|---|
| `kokimoki/0.43` | PocketBase v0.43 | Current. New features land here. |
| `kokimoki/0.40` | PocketBase v0.40 | Fixes only. |

## Using it

Build the standalone binary:

```sh
git clone https://github.com/kokimoki/pocketbase
cd pocketbase/kokimoki
CGO_ENABLED=0 go build ./cmd/pocketbase
./pocketbase serve
```

It behaves like upstream's `pocketbase` binary, with our packages registered and no
self-update command.

As a Go library, the module path is upstream's, so a project selects this distribution with a
`replace` directive and adds our module beside it:

```
require (
    ganigeorgiev.com/pocketbase/pocketbase v0.43.3
    github.com/kokimoki/pocketbase/kokimoki v0.2.1
)

replace ganigeorgiev.com/pocketbase/pocketbase => github.com/kokimoki/pocketbase v0.43.3-kokimoki.1
```

## How this repository is kept

Each branch is a PocketBase release plus our commits. What we change inside PocketBase's own
code, and why, is listed in [KOKIMOKI.md](KOKIMOKI.md), together with how a new PocketBase
release is taken.

## Security

Report a vulnerability in PocketBase itself to the PocketBase project, as
[SECURITY.md](SECURITY.md) says. Report a problem in our additions through this repository's
[security advisories](https://github.com/kokimoki/pocketbase/security/advisories/new).

## License

MIT, like PocketBase. See [LICENSE.md](LICENSE.md).
