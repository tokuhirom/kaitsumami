.PHONY: build test lint demo

build:
	go build -o kaitsumami ./cmd/kaitsumami

test:
	go test ./... -race

lint:
	golangci-lint run ./...

# 偽の外部サービス(番組、AI API、番組検索、S3)を立てる。README の「API キーなしで試す」を参照。
demo:
	go run ./tools/fakeserver
