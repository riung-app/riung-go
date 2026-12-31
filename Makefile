# Maintainer tasks.
#
#   make check                    format check, vet and tests
#   make latest                   the last released version
#   make release VERSION=v0.1.1   check, push main, tag, push the tag, register with the Go proxy
#
# A released version is permanent: the Go proxy keeps it forever. Never move or
# delete a tag; fix a bad release with the next version.

MODULE := github.com/riung-app/riung-go

.PHONY: check latest release

check:
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...
	go test -race -count=1 ./...

latest:
	@git describe --tags --abbrev=0

release:
	@echo "$(VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "usage: make release VERSION=v0.1.1"; exit 1; }
	@test "$$(git branch --show-current)" = main || { echo "release from main only"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "commit your changes first"; exit 1; }
	@! git rev-parse -q --verify "refs/tags/$(VERSION)" >/dev/null || { echo "$(VERSION) already exists"; exit 1; }
	@$(MAKE) check
	git push origin main
	git tag $(VERSION)
	git push origin $(VERSION)
	GOPROXY=https://proxy.golang.org go list -m $(MODULE)@$(VERSION)
