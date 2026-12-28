# Dorothy Repository Guidelines

For essays under `philosophy/`, follow the separate rules in [`philosophy/AGENTS.md`](philosophy/AGENTS.md).

## Go Formatting & Linting

This repository enforces strict `gofmt` formatting and `golangci-lint` static analysis in CI (`.github/workflows/lint.yml`) and via pre-commit hooks (`.pre-commit-config.yaml`).

### Install Pre-Commit Hooks

Install [`pre-commit`](https://pre-commit.com/) and [`golangci-lint`](https://golangci-lint.run/) (`v2.16.0` or compatible with the Go version in `go.mod`), then enable the local hooks:

```sh
pre-commit install
```

### Local Verification Commands

Run these checks before committing or opening a pull request:

```sh
# Check formatting (must return empty output; run `gofmt -w .` to fix)
gofmt -l .

# Run go vet across all packages
go vet ./...

# Run golangci-lint using .golangci.yml
golangci-lint run ./...
```
