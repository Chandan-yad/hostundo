Closes #

## What this changes

## How I tested it

- [ ] `gofmt -l .` prints nothing, and `go vet ./...` and `go test ./...` pass (on macOS, also `GOOS=linux go build ./...`)
- [ ] New parsing or undo steps have tests
- [ ] No secret value or file content can reach any output; no shell; no new dependency
