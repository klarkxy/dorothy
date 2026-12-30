# Dorothy Repository Instructions

## Environment Setup

- Go toolchain version is declared in `go.mod` (`go 1.27.3`).
- Local environment bootstrap is defined in `.agents/environment.json`:
  ```sh
  go mod download && go build ./...
  ```

## Local CI Verification

Run the exact commands executed by `.github/workflows/ci.yml` before pushing changes:

1. **Build all packages and binaries (`./cmd/doro` and `./cmd/dorothy`)**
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
4. **Run the isolated headless `doro` CLI smoke check**
   ```sh
   tmp_dir="$(mktemp -d)"
   go build -o "$tmp_dir/doro" ./cmd/doro
   python3 -I scripts/check-headless.py "$tmp_dir/doro"
   rm -rf "$tmp_dir"
   ```

## Repository Conventions

- `history/**` is append-only and checked by `.github/workflows/history.yml` via `python3 -I scripts/check-history.py HEAD^1 HEAD`. Do not modify or delete existing history records.
- For essays under `philosophy/`, follow the writing guidelines in `philosophy/AGENTS.md`.
