export GOFLAGS ?= -p=2
export GOMEMLIMIT ?= 1GiB

.PHONY: test
test:
	go test -count=1 ./...
