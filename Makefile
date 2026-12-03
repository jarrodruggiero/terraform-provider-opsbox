export GOFLAGS ?= -p=2
export GOMEMLIMIT ?= 1GiB

# Go runs the test binaries it builds from GOTMPDIR, and Terraform runs the
# provider that test-manager builds from pytest's temporary directory. Both
# stay in the repository, because some hosts mount /tmp noexec.
TMP := $(CURDIR)/.tmp
export GOTMPDIR ?= $(TMP)/go

# Extra go test flags, such as -race in CI.
TESTFLAGS ?=

.PHONY: check
check:
	@mkdir -p "$(GOTMPDIR)"
	@unformatted="$$(gofmt -l $$(find . -name '*.go' -not -path './.tmp/*'))"; \
	if [ -n "$$unformatted" ]; then echo "Not formatted with gofmt: $$unformatted"; exit 1; fi
	go vet ./...
	terraform fmt -check -recursive examples

.PHONY: test
test:
	@mkdir -p "$(GOTMPDIR)"
	go test -count=1 $(TESTFLAGS) ./...

OPSBOX_SOURCE ?= ../opsbox

.PHONY: test-manager
test-manager:
	@mkdir -p "$(GOTMPDIR)" "$(TMP)"
	PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$(abspath $(OPSBOX_SOURCE))/rootfs/usr/local/lib:$(abspath $(OPSBOX_SOURCE))/tests/manager" python3 -m pytest -p no:cacheprovider -q --basetemp="$(TMP)/pytest" tests/test_manager.py
