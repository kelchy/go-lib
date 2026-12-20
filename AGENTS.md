# Repository instructions

- Maintain 100% unit test coverage for every package. Add or update unit tests for uncovered behavior and edge cases whenever you change code.
- Test every change before considering it complete. Run the relevant package tests, and run the full test suite when the change can affect other packages. Report any tests that could not be run.

## Standard versions

- All modules use the same Go version in `go.mod` (currently `go 1.27.0`) and the same pinned golangci-lint version in each module `Makefile` (currently `v2.16.0`). Workflow `go-version` matches the `go.mod` version.
- Upgrade Go and golangci-lint together: bump every module's `go` directive, workflow `go-version`, and Makefile lint pin in one change, fix any lint findings the new versions surface, and give each changed module a minor version bump.

## Documentation

- Every feature or release change updates the documentation in the same pull request: the changed module's `README.md`, and the root `README.md` when a module is added, removed or renamed, or its purpose, features or usage change. A version bump with no user-visible change needs no README edit, but check before assuming.
- A new module ships with its own `README.md` (purpose, install/import path, minimal usage, options and defaults) and a row in the root README module table, in the same pull request that adds the module.
- Keep README examples copy-paste correct: import paths, function signatures, environment variables and version pins must match the code being released. Verify relative links resolve.
