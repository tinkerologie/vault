VERSION := $(shell cat VERSION)
BINARY := vault
BUILD_DIR := build
GOOS := linux
GOARCH := amd64
DATE := $(shell date '+%Y.%m.%d')
HASH := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")

# Per-package Go test limit, the same as in .github/workflows/ci.yml. Go's own
# default of 10m is close to what internal/runner needs (#986).
GO_TEST_TIMEOUT := 20m

LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.buildDate=$(DATE) \
	-X main.commit=$(HASH)

ANSIBLE_CMD := cd ansible && ansible-playbook -i inventory.yml ansible.yml

.PHONY: all build build-local build-windows build-web test test-pkg test-third-party test-race-nfs test-short test-coverage test-ansible clean lint security-check deploy verify redeploy deps pre-commit-install pre-commit-run package docker-build docker-push

all: test build-local

# ── Plugin lifecycle (Ansible-driven) ──────────────────────────────────────────

build:
	$(ANSIBLE_CMD) --tags build

deploy:
	$(ANSIBLE_CMD) --tags deploy

verify:
	$(ANSIBLE_CMD) --tags verify

redeploy:
	$(ANSIBLE_CMD) --tags redeploy

# ── Local development utilities ────────────────────────────────────────────────

deps:
	go mod download
	go mod tidy

# CHANGELOG.md must live next to the //go:embed directive in
# internal/release/. Go's embed rules forbid parent-directory paths,
# so we copy from the repo root. The copy is gitignored so the repo
# root remains the single source of truth.
internal/release/CHANGELOG.md: CHANGELOG.md
	@mkdir -p internal/release
	cp CHANGELOG.md internal/release/CHANGELOG.md

build-web:
	cd web && npm ci && npm run build

build-local: internal/release/CHANGELOG.md build-web
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-linux-amd64 ./cmd/vault/

# Windows build of the same binary; only `vault recover` is supported there
# (issue #313).
build-windows: internal/release/CHANGELOG.md build-web
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-windows-amd64.exe ./cmd/vault/

test: internal/release/CHANGELOG.md test-third-party
	go test ./internal/... ./cmd/... ./scripts/... -v -timeout $(GO_TEST_TIMEOUT)

# Run one whole package the way CI does: make test-pkg PKG=./internal/runner
test-pkg: internal/release/CHANGELOG.md
	@test -n "$(PKG)" || { echo "usage: make test-pkg PKG=./internal/runner" >&2; exit 2; }
	go test $(PKG) -count=1 -timeout $(GO_TEST_TIMEOUT)

# Patched upstream modules under third_party/ are separate Go modules, so the
# root ./... patterns never reach their tests (issue #498).
test-third-party:
	cd third_party/dnssd && go test ./... -count=1

# The NFS adapter's mount, unmount, and background retry run concurrently, and
# a single -count=1 run once hid a data race and a hang in them (#981). Repeat
# their tests under the race detector, which needs cgo.
test-race-nfs:
	CGO_ENABLED=1 go test ./internal/storage/ -run 'NFS' -race -count=5

test-short: internal/release/CHANGELOG.md
	go test ./internal/... ./cmd/... -short

test-ansible:
	python3 -m unittest discover -s ansible/tests -v

test-coverage: internal/release/CHANGELOG.md
	go test ./internal/... ./cmd/... -coverprofile=coverage.out -covermode=atomic -coverpkg=./internal/...,./cmd/...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

clean:
	rm -rf $(BUILD_DIR)
	rm -rf web/dist
	rm -rf web/coverage
	rm -f coverage.out coverage.html

# ── Release packaging ──────────────────────────────────────────────────────────

release: internal/release/CHANGELOG.md build-web
	@echo "Cross-compiling for Linux/amd64..."
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-linux-amd64 ./cmd/vault/

package: release
	@echo "Creating plugin package..."
	@rm -rf $(BUILD_DIR)/pkg
	@mkdir -p $(BUILD_DIR)/pkg/usr/local/sbin
	@mkdir -p $(BUILD_DIR)/pkg/etc/rc.d
	@mkdir -p $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)
	@mkdir -p $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/ui
	cp $(BUILD_DIR)/$(BINARY)-linux-amd64 $(BUILD_DIR)/pkg/usr/local/sbin/$(BINARY)
	cp plugin/rc.vault $(BUILD_DIR)/pkg/etc/rc.d/rc.vault
	cp -r plugin/pages/*.page $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/
	cp -r plugin/pages/include $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/
	cp plugin/README.md $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/README.md
	cp -r web/dist/. $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/ui/
	cp -r plugin/event $(BUILD_DIR)/pkg/usr/local/emhttp/plugins/$(BINARY)/
	@# Store every entry as root:root. installpkg runs as root and applies the
	@# archive's owners, so a package built by the CI runner (UID 1001) used to
	@# hand /usr, /usr/local/emhttp and /etc to that UID on install (#514).
	sh scripts/make-package-archive.sh $(BUILD_DIR)/pkg $(BUILD_DIR)/$(BINARY)-$(VERSION).txz
	@echo "Package created: $(BUILD_DIR)/$(BINARY)-$(VERSION).txz"

lint:
	GOOS=$(GOOS) GOARCH=$(GOARCH) golangci-lint run --config .golangci.yml --max-issues-per-linter 0 --max-same-issues 0 ./...

lint-web:
	cd web && npm run lint

security-check:
	gosec -fmt=text -exclude-dir=vendor -exclude-dir=build -exclude-dir=third_party -exclude=G104,G106,G110,G115,G117,G204,G301,G304,G305,G306,G703 -severity=medium -confidence=medium ./...
	@GOVULNCHECK="$$(command -v govulncheck || true)"; \
	if [ -z "$$GOVULNCHECK" ]; then \
		echo "Installing govulncheck..."; \
		go install golang.org/x/vuln/cmd/govulncheck@latest; \
		GOVULNCHECK="$$(go env GOPATH)/bin/govulncheck"; \
	fi; \
	"$$GOVULNCHECK" ./... && cd third_party/dnssd && "$$GOVULNCHECK" ./...
	go mod verify
	cd third_party/dnssd && go mod verify

pre-commit-install:
	@echo "Installing pre-commit hooks..."
	pre-commit install
	pre-commit install --hook-type commit-msg

pre-commit-run:
	pre-commit run --all-files

# ── Docker ────────────────────────────────────────────────────────────────────

docker-build:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(HASH) --build-arg BUILD_DATE=$(DATE) -t vault-replica:$(VERSION) .

docker-push: docker-build
	docker tag vault-replica:$(VERSION) ruaandeysel/vault-replica:$(VERSION)
	docker tag vault-replica:$(VERSION) ruaandeysel/vault-replica:latest
	docker push ruaandeysel/vault-replica:$(VERSION)
	docker push ruaandeysel/vault-replica:latest
