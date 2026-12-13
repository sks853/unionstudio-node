# UnionStudioNode —— US 内核 + router 插件的组合工程
# 面向 POSIX 环境；Windows 请使用 scripts/build.ps1 与 scripts/release.ps1。

VERSION := $(shell cat VERSION)
OUT     := dist

.PHONY: all build run test vet fmt fmt-check clean submodules

all: build

# 组装 = 编译内核 + 构建插件 + 拼目录 + 写配置（逻辑在 cmd/assemble）
build:
	go run ./cmd/assemble -out $(OUT)

run:
	go run ./cmd/assemble -out $(OUT) -run

# 子模块按 .gitmodules 里固定的提交拉取；--depth 1 只取那一个提交。
submodules:
	git submodule update --init --recursive --depth 1

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "$$out"; exit 1; fi

clean:
	rm -rf dist bin