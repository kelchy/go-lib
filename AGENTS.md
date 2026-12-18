# Repository instructions

- Maintain 100% unit test coverage for every package. Add or update unit tests for uncovered behavior and edge cases whenever you change code.
- Test every change before considering it complete. Run the relevant package tests, and run the full test suite when the change can affect other packages. Report any tests that could not be run.

## Standard versions

- All modules use the same Go version in `go.mod` (currently `go 1.27.0`) and the same pinned golangci-lint version in each module `Makefile` (currently `v2.16.0`). Workflow `go-version` matches the `go.mod` version.
- Upgrade Go and golangci-lint together: bump every module's `go` directive, workflow `go-version`, and Makefile lint pin in one change, fix any lint findings the new versions surface, and give each changed module a minor version bump.
