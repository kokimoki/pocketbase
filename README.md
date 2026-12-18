# kokimoki PocketBase

kokimoki's distribution of [PocketBase](https://pocketbase.io), the open source backend in a
single file: a SQLite database with realtime subscriptions, authentication, file storage, an
admin dashboard and a JavaScript hook engine.

It is PocketBase's source with a few additions of our own, kept on the PocketBase lines that
[kokimoki](https://kokimoki.app) hosts. It is built on PocketBase by Gani Georgiev and
contributors, and is not affiliated with or endorsed by the PocketBase project. The original
lives at <https://ganigeorgiev.com/pocketbase/pocketbase>, and its documentation at
<https://pocketbase.io/docs> applies here unchanged.

## What this branch is

This is the `0.40` line: PocketBase v0.40 with security and bug fixes only. New features, such as
background work, are on [`kokimoki/0.43`](https://github.com/kokimoki/pocketbase/tree/kokimoki/0.43).

## Lines

| Branch | Based on | State |
|---|---|---|
| `kokimoki/0.43` | PocketBase v0.43 | Current. New features land here. |
| `kokimoki/0.40` | PocketBase v0.40 | Fixes only. |

## Using it

As a Go library, the module path is PocketBase's, so a project selects this line with a
`replace` directive:

```
require github.com/pocketbase/pocketbase v0.40.6

replace github.com/pocketbase/pocketbase => github.com/kokimoki/pocketbase v0.40.6-kokimoki.2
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
