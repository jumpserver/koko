NAME=koko
BUILDDIR=build

VERSION ?= Unknown
BuildTime := $(shell date -u '+%Y-%m-%d %I:%M:%S%p')
COMMIT := $(shell git rev-parse HEAD)
GOVERSION := $(shell go version)
CipherKey := $(shell head -c 100 /dev/urandom | base64 | head -c 32)

BASEPATH := $(shell pwd)
KOKOSRCFILE := $(BASEPATH)/cmd/koko/

GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)

LDFLAGS=-w -s

KOKOLDFLAGS+=-X 'main.Buildstamp=$(BuildTime)'
KOKOLDFLAGS+=-X 'main.Githash=$(COMMIT)'
KOKOLDFLAGS+=-X 'main.Goversion=$(GOVERSION)'
KOKOLDFLAGS+=-X 'main.Version=$(VERSION)'
KOKOLDFLAGS+=-X 'github.com/jumpserver/koko/pkg/config.CipherKey=$(CipherKey)'

KOKOBUILD=build -trimpath -ldflags "$(KOKOLDFLAGS) ${LDFLAGS}"

UIDIR=ui

define koko_go
	@set -e; \
	export GOOS=$(1) GOARCH=$(2) CGO_ENABLED=1; \
	pc="$$(./utils/setup-libghostty-vt.sh)"; \
	PKG_CONFIG_PATH="$$pc$${PKG_CONFIG_PATH:+:$$PKG_CONFIG_PATH}" go $(3)
endef

define make_artifact_full
	$(call koko_go,$(1),$(2),$(KOKOBUILD) -o $(BUILDDIR)/$(NAME)-$(1)-$(2) $(KOKOSRCFILE))
	mkdir -p $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/locale/
	cp $(BUILDDIR)/$(NAME)-$(1)-$(2) $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/$(NAME)
	cp README.md $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/README.md
	cp LICENSE $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/LICENSE
	cp config_example.yml $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/config_example.yml
	cp entrypoint.sh $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/entrypoint.sh
	cp utils/init-kubectl.sh $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/init-kubectl.sh
	cp -r locale/* $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2)/locale/

	cd $(BUILDDIR) && tar -czvf $(NAME)-$(VERSION)-$(1)-$(2).tar.gz $(NAME)-$(VERSION)-$(1)-$(2)
	rm -rf $(BUILDDIR)/$(NAME)-$(VERSION)-$(1)-$(2) $(BUILDDIR)/$(NAME)-$(1)-$(2)
endef

.PHONY: build all local koko-ui libghostty-vt
build: $(UIDIR)/dist/index.html
	$(call koko_go,$(GOOS),$(GOARCH),$(KOKOBUILD) -o $(BUILDDIR)/$(NAME) $(KOKOSRCFILE))

all: local
	@echo "CGO builds are packaged per platform. make all now builds only $(GOOS)-$(GOARCH)."

local: koko-ui
	$(call make_artifact_full,$(GOOS),$(GOARCH))

darwin-amd64: koko-ui
	$(call make_artifact_full,darwin,amd64)

darwin-arm64: koko-ui
	$(call make_artifact_full,darwin,arm64)

linux-amd64: koko-ui
	$(call make_artifact_full,linux,amd64)

linux-arm64: koko-ui
	$(call make_artifact_full,linux,arm64)

libghostty-vt:
	@./utils/setup-libghostty-vt.sh

koko-ui $(UIDIR)/dist/index.html:
	@echo "build ui"
	@cd $(UIDIR) && yarn install && yarn build

.PHONY: docker
docker:
	@echo "build docker images"
	docker buildx build --build-arg VERSION=$(VERSION) -t jumpserver/koko:$(VERSION)-ce . --load

.PHONY: docker-ee
docker-ee:docker
	@echo "build docker images"
	docker buildx build --build-arg VERSION=$(VERSION) -t jumpserver/koko-ee:$(VERSION)-ce -f Dockerfile-ee . --load

.PHONY: clean
clean:
	-rm -rf $(BUILDDIR)
	-rm -rf $(UIDIR)/dist/*

.PHONY: run
run: $(UIDIR)/dist/index.html
	$(call koko_go,$(GOOS),$(GOARCH),run ./cmd/koko/)

.PHONY: run-ui
run-ui:
	cd $(UIDIR) && yarn run serve
