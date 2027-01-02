# Dorothy Repository Instructions

## Environment Setup

- Go toolchain version is declared in `go.mod` (`go 1.27.3`).
- Local environment bootstrap is defined in `.agents/environment.json`:
  ```sh
  go mod download && go build ./...
  ```

## Go Formatting & Linting

This repository enforces strict `gofmt` formatting and `golangci-lint` static analysis in CI (`.github/workflows/lint.yml`) and via pre-commit hooks (`.pre-commit-config.yaml`).

### Install Pre-Commit Hooks

Install [`pre-commit`](https://pre-commit.com/) and [`golangci-lint`](https://golangci-lint.run/) (`v2.16.0` or compatible with the Go version in `go.mod`), then enable the local hooks:

```sh
pre-commit install
```

### Local Lint Verification

Run these checks before committing or opening a pull request:

```sh
# Check formatting (must return empty output; run `gofmt -w .` to fix)
gofmt -l .

# Run go vet across all packages
go vet ./...

# Run golangci-lint using .golangci.yml (host OS and Windows build tags)
golangci-lint run ./...
GOOS=windows golangci-lint run ./...
```

## Local CI Verification

Run the exact commands executed by `.github/workflows/ci.yml` before pushing changes:

1. **Build all packages and binaries (`./cmd/dorothy` and `./cmd/dorothy-desktop`)**
   ```sh
   go build ./...
   ```
2. **Run static analysis**
   ```sh
   go vet ./...
   ```
3. **Run the full test suite with the race detector and test caching disabled**
   ```sh
   go test -race -count=1 ./...
   ```
4. **Run the isolated headless `dorothy` CLI smoke check**
   ```sh
   tmp_dir="$(mktemp -d)"
   go build -o "$tmp_dir/dorothy" ./cmd/dorothy
   python3 -I scripts/check-headless.py "$tmp_dir/dorothy"
   rm -rf "$tmp_dir"
   ```

## Repository Conventions

- `history/**` is append-only and checked by `.github/workflows/history.yml` via `python3 -I scripts/check-history.py HEAD^1 HEAD`. Do not modify or delete existing history records.
- For essays under `philosophy/`, follow the writing guidelines in [`philosophy/AGENTS.md`](philosophy/AGENTS.md).
