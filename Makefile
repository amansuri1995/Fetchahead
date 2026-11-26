.PHONY: build check test lint fuzz golden bench interop snapshot tau-bench clean

TAU_DIR := data/tau-bench/historical_trajectories

build:
	CGO_ENABLED=0 go build -trimpath -o fetchahead ./cmd/fetchahead

check: lint test

test:
	go vet ./...
	go test -race -count=1 ./...

lint:
	golangci-lint run ./...

fuzz:
	go test -run '^$$' -fuzz=FuzzCanonical -fuzztime=60s ./internal/canon
	go test -run '^$$' -fuzz=FuzzScanEvents -fuzztime=60s ./internal/mcp

# Public tau-bench trajectories (about 50 MB) for the golden test and benchmark.
tau-bench:
	@if [ ! -d $(TAU_DIR) ]; then \
		mkdir -p data && \
		git clone --depth 1 --filter=blob:none --sparse https://github.com/sierra-research/tau-bench.git data/tau-bench && \
		git -C data/tau-bench sparse-checkout set historical_trajectories; \
	fi

golden: tau-bench
	FETCHAHEAD_TAU_DIR=$(TAU_DIR) go test -count=1 -run TestGoldenTauBench -v ./internal/predict

bench: tau-bench build
	./fetchahead bench predict --data $(TAU_DIR)
	./fetchahead bench replay --data $(TAU_DIR) --scale 1 --concurrency 200

interop: build
	cd interop && npm ci --no-audit --no-fund && FETCHAHEAD_BIN=../fetchahead node interop.mjs

snapshot:
	goreleaser release --snapshot --clean --skip=sign,sbom

clean:
	rm -rf fetchahead dist
