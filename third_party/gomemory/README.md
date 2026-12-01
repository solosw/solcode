# gomemory snapshot

Source: `git@github.com:solosw/gomemory.git`, commit `2c54b55cd5341960c6a59d273eca37bb6bdb4418`. Copied from the local checkout with these unpublished changes:

- Normalize the module path and internal imports to `github.com/solosw/gomemory`.
- Allow SQLite text-only storage without an embedding space; vector operations require an explicitly configured space. Includes the text-only regression tests.

This snapshot retains library Go sources and tests plus `go.mod` and `go.sum`. Examples, benchmarks, generated data, databases and repository metadata are excluded. Solcode uses a relative module replacement so its build does not depend on another checkout.

The upstream snapshot contains no standalone LICENSE or NOTICE. Integration here is authorized by the repository owner; no license or copyright holder has been invented. Original source notices are preserved.

Validation (from this directory): `GOWORK=off GOPROXY=off go test ./...`.
