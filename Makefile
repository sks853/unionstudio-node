# UnionStudioNode —— 聚合网关
# 面向 POSIX 环境；Windows 请使用 scripts/build.ps1 与 scripts/release.ps1。

APP     := unionstudionode
CMD     := ./cmd/unionstudionode
VERSION := $(shell cat VERSION)
OUT     := bin/$(APP)

LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test vet fmt fmt-check run clean

all: build

build:
	@mkdir -p bin
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(OUT) $(CMD)

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "$$out"; exit 1; fi

run:
	go run $(CMD)

clean:
	rm -rf bin dist
