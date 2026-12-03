export GOFLAGS ?= -p=2
export GOMEMLIMIT ?= 1GiB

.PHONY: test
test:
	go test -count=1 ./...

OPSBOX_SOURCE ?= ../opsbox

.PHONY: test-manager
test-manager:
	PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$(abspath $(OPSBOX_SOURCE))/rootfs/usr/local/lib:$(abspath $(OPSBOX_SOURCE))/tests/manager" python3 -m pytest -p no:cacheprovider -q tests/test_manager.py
