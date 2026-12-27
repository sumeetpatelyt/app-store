.PHONY: generate build test dev fmt

# NOTE: this server intentionally has no local Go toolchain; builds and tests
# run in GitHub Actions (.github/workflows/). These targets exist for any
# machine that does have Go installed.

generate:
	go install github.com/a-h/templ/cmd/templ@latest
	templ generate

build: generate
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/kaliya-store ./cmd/server

test: generate
	go mod tidy
	go vet ./...
	go test ./...

dev: generate
	go run ./cmd/server serve
