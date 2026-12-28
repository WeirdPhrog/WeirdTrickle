-include .config

#
# Environment
#

# Package info

PKG_NAME := magitrickle
PKG_DESCRIPTION := WeirdTrickle DNS-based routing application
PKG_LICENSE := GPL-3.0-or-later
PKG_URL := https://github.com/WeirdPhrog/WeirdTrickle
PKG_MAINTAINER := WeirdPhrog; based on MagiTrickle by Vladimir Avtsenov

# VERSION is the source of truth for local builds and CI. A release tag must
# match it; the workflow validates this before building or publishing anything.
PKG_VERSION ?= $(strip $(shell cat VERSION))
PKG_VERSION_DISPLAY ?= $(PKG_VERSION)
# Optional manual WebUI marker: make PKG_VERSION_PRERELEASE=1.
# This does not change the backend or package version.
PKG_VERSION_PRERELEASE ?=
PKG_REVISION ?= 1

# Export variables for recursive make executions

export PKG_VERSION
export PKG_REVISION
export PKG_VERSION_DISPLAY
export PKG_VERSION_PRERELEASE

# Directories

BUILDS_DIR := ./.build
STAMPS_DIR := $(BUILDS_DIR)/.stamps

UNIQUE_NAME := $(PLATFORM)_$(TARGET)
BUILD_DIR := $(BUILDS_DIR)/$(UNIQUE_NAME)
COMPILE_DIR := $(BUILD_DIR)/compile

ROOT_DIR := $(BUILD_DIR)/root
ROOT_APK_DIR := $(BUILD_DIR)/root_apk
BIN_DIR := $(ROOT_DIR)/bin
ETC_DIR := $(ROOT_DIR)/etc
LIB_DIR := $(ROOT_DIR)/lib
USRSHARE_DIR := $(ROOT_DIR)/usr/share
STATE_DIR := $(ROOT_DIR)/var/lib/magitrickle

ifeq ($(PLATFORM),entware)
	BIN_DIR := $(ROOT_DIR)/opt/bin
	ETC_DIR := $(ROOT_DIR)/opt/etc
	LIB_DIR := $(ROOT_DIR)/opt/lib
	USRSHARE_DIR := $(ROOT_DIR)/opt/usr/share
	STATE_DIR := $(ROOT_DIR)/opt/var/lib/magitrickle

	GO_TAGS += entware
	ifeq ($(filter %_kn,$(TARGET)),$(TARGET))
		GO_TAGS += entware_kn
	endif
endif

ifeq ($(PLATFORM),openwrt)
	BIN_DIR := $(ROOT_DIR)/usr/bin
	ETC_DIR := $(ROOT_DIR)/etc
	LIB_DIR := $(ROOT_DIR)/lib
	USRSHARE_DIR := $(ROOT_DIR)/usr/share
	STATE_DIR := $(ROOT_DIR)/etc/magitrickle/state

	GO_TAGS += openwrt
endif

IPK_DIR := $(BUILD_DIR)/ipk
IPK_CONTROL_DIR := $(IPK_DIR)/control

APK_DIR := $(BUILD_DIR)/apk

# Build properties

GO_FLAGS := \
	$(if $(GOOS),GOOS="$(GOOS)") \
	$(if $(GOARCH),GOARCH="$(GOARCH)") \
	$(if $(GOMIPS),GOMIPS="$(GOMIPS)") \
	$(if $(GOARM),GOARM="$(GOARM)") \
	$(if $(GO386),GO386="$(GO386)") \

GO_PARAMS = -v -trimpath -ldflags="-X 'magitrickle/constant.Version=$(PKG_VERSION)' -w -s" $(if $(GO_TAGS),-tags "$(GO_TAGS)")

ifeq ($(shell id -u),0)
	ROOT_WRAP :=
else
	ROOT_WRAP := fakeroot --
endif

# Incremental data

BACKEND_DEPENDENCIES := ./src/backend/go.mod ./src/backend/go.sum
BACKEND_SOURCES := $(shell find ./src/backend -type f -name '*.go' 2>/dev/null)
BACKEND_SOURCES += $(BACKEND_DEPENDENCIES)
BACKEND_BUILD_PROPERTIES := PLATFORM=\"$(PLATFORM)\" TARGET=\"$(TARGET)\" GOOS=\"$(GOOS)\" GOARCH=\"$(GOARCH)\" GOMIPS=\"$(GOMIPS)\" GOARM=\"$(GOARM)\" GO386=\"$(GO386)\" GO_TAGS=\"$(GO_TAGS)\" PKG_VERSION=\"$(PKG_VERSION)\"

FRONTEND_DEPENDENCIES := ./src/frontend/package.json ./src/frontend/package-lock.json
FRONTEND_SOURCES := $(shell find ./src/frontend/src -type f 2>/dev/null)
FRONTEND_SOURCES += ./src/frontend/vite.config.ts ./src/frontend/tsconfig.json
FRONTEND_SOURCES += $(FRONTEND_DEPENDENCIES)
FRONTEND_BUILD_PROPERTIES := PKG_VERSION_DISPLAY=\"$(PKG_VERSION_DISPLAY)\" PKG_VERSION_PRERELEASE=\"$(PKG_VERSION_PRERELEASE)\"

# Packaging data

BUILD_KEY_APK_SEC ?= private-key.pem
BUILD_KEY_APK_PUB ?= public-key.pem

#
# Targets
#

.PHONY: all clear clean download download_backend download_frontend redownload redownload_backend redownload_frontend build build_backend build_frontend rebuild rebuild_backend rebuild_frontend prepare_files package package_ipk swagger FORCE

all: download build package

swagger:
	cd ./src/backend && go run github.com/swaggo/swag/cmd/swag@v1.16.6 init --dir ./api --generalInfo doc.go --output ../../docs --outputTypes yaml

clear:
	rm -rf ./src/frontend/dist
	rm -rf "$(BUILD_DIR)"

clean:
	rm -rf "$(BUILDS_DIR)"

redownload: redownload_backend redownload_frontend

download: download_backend download_frontend

rebuild: rebuild_backend rebuild_frontend

build: build_backend build_frontend

# Backend

$(STAMPS_DIR)/download-backend: $(BACKEND_DEPENDENCIES)
	cd ./src/backend && go mod tidy

	@mkdir -p $(STAMPS_DIR)
	@touch "$(STAMPS_DIR)/download-backend"

download_backend: $(STAMPS_DIR)/download-backend

redownload_backend:
	@rm -f "$(STAMPS_DIR)/download-backend"
	$(MAKE) download_backend

$(STAMPS_DIR)/build-properties-backend-$(UNIQUE_NAME): FORCE
	@mkdir -p $(STAMPS_DIR)
	@echo "$(BACKEND_BUILD_PROPERTIES)" | cmp -s - $@ || echo "$(BACKEND_BUILD_PROPERTIES)" > $@

$(STAMPS_DIR)/build-backend-$(UNIQUE_NAME): $(STAMPS_DIR)/download-backend $(BACKEND_SOURCES) $(STAMPS_DIR)/build-properties-backend-$(UNIQUE_NAME)
	mkdir -p "$(COMPILE_DIR)"
	cd ./src/backend && $(GO_FLAGS) go build $(GO_PARAMS) -o "../../$(COMPILE_DIR)/magitrickled" ./cmd/magitrickled
ifneq ($(filter $(GOARCH),riscv64 mips64 mips64le loong64),$(GOARCH))
	upx -9 --lzma "$(COMPILE_DIR)/magitrickled"
endif

	@mkdir -p $(STAMPS_DIR)
	@touch "$(STAMPS_DIR)/build-backend-$(UNIQUE_NAME)"

build_backend: $(STAMPS_DIR)/build-backend-$(UNIQUE_NAME)

rebuild_backend:
	@rm -f "$(STAMPS_DIR)/build-backend"
	$(MAKE) build_backend

# Frontend

$(STAMPS_DIR)/download-frontend: $(FRONTEND_DEPENDENCIES)
	cd ./src/frontend && npm install

	@mkdir -p $(STAMPS_DIR)
	@touch "$(STAMPS_DIR)/download-frontend"

download_frontend: $(STAMPS_DIR)/download-frontend

redownload_frontend:
	@rm -f "$(STAMPS_DIR)/download-frontend"
	$(MAKE) download_frontend

$(STAMPS_DIR)/build-properties-frontend: FORCE
	@mkdir -p $(STAMPS_DIR)
	@echo "$(FRONTEND_BUILD_PROPERTIES)" | cmp -s - $@ || echo "$(FRONTEND_BUILD_PROPERTIES)" > $@

$(STAMPS_DIR)/build-frontend: $(STAMPS_DIR)/download-frontend $(FRONTEND_SOURCES) $(STAMPS_DIR)/build-properties-frontend
	cd ./src/frontend && VITE_PKG_VERSION="$(PKG_VERSION_DISPLAY)" VITE_PKG_VERSION_IS_DEV=$(if $(PKG_VERSION_PRERELEASE),true,false) npm run build

	@mkdir -p $(STAMPS_DIR)
	@touch "$(STAMPS_DIR)/build-frontend"

build_frontend: $(STAMPS_DIR)/build-frontend

rebuild_frontend:
	@rm -f "$(STAMPS_DIR)/build-frontend"
	$(MAKE) build_frontend

# Packaging

define _copy_files
	if [ -d $(1)/_ipk/control ]; then mkdir -p $(IPK_CONTROL_DIR); cp -r $(1)/_ipk/control/* $(IPK_CONTROL_DIR); fi
	if [ -d $(1)/_apk ]; then mkdir -p $(APK_DIR); cp -r $(1)/_apk/* $(APK_DIR); fi
	if [ -d $(1)/bin ]; then mkdir -p $(BIN_DIR); cp -r $(1)/bin/* $(BIN_DIR); fi
	if [ -d $(1)/etc ]; then mkdir -p $(ETC_DIR); cp -r $(1)/etc/* $(ETC_DIR); fi
	if [ -d $(1)/lib ]; then mkdir -p $(LIB_DIR); cp -r $(1)/lib/* $(LIB_DIR); fi
	if [ -d $(1)/usr/share ]; then mkdir -p $(USRSHARE_DIR); cp -r $(1)/usr/share/* $(USRSHARE_DIR); fi
	if [ -d $(1)/var/lib/magitrickle ]; then mkdir -p $(STATE_DIR); cp -r $(1)/var/lib/magitrickle/* $(STATE_DIR); fi
endef

prepare_files: build
	rm -rf "$(ROOT_DIR)"
	mkdir -p "$(BIN_DIR)"
	cp "$(COMPILE_DIR)/magitrickled" "$(BIN_DIR)/magitrickled"
	mkdir -p "$(USRSHARE_DIR)/magitrickle/skins/default"
	cp -r ./src/frontend/dist/* "$(USRSHARE_DIR)/magitrickle/skins/default"
	$(call _copy_files,./files/common)
	$(if $(filter entware,$(PLATFORM)), $(call _copy_files,./files/entware))
	$(if $(filter entware,$(PLATFORM)), $(if $(filter %_kn,$(TARGET)), $(call _copy_files,./files/entware_kn)))
	$(if $(filter openwrt,$(PLATFORM)), $(call _copy_files,./files/openwrt))
ifeq ($(PLATFORM),entware)
	cp install.sh "$(BIN_DIR)/weirdtrickle-update"
	chmod 755 "$(BIN_DIR)/weirdtrickle-update"
	ln -sf weirdtrickle-update "$(BIN_DIR)/magitrickle-update"
endif

$(BUILD_KEY_APK_SEC):
	openssl ecparam -name prime256v1 -genkey -noout -out $(BUILD_KEY_APK_SEC)

$(BUILD_KEY_APK_PUB): $(BUILD_KEY_APK_SEC)
	openssl ec -in $(BUILD_KEY_APK_SEC) -pubout > $(BUILD_KEY_APK_PUB)

package:
ifeq ($(PLATFORM),openwrt)
	$(MAKE) package_ipk
	$(MAKE) package_apk
endif
ifeq ($(PLATFORM),entware)
	$(MAKE) package_ipk
endif

package_ipk: prepare_files
	mkdir -p "$(IPK_DIR)"
	echo '2.0' > $(IPK_DIR)/debian-binary

	mkdir -p $(IPK_CONTROL_DIR)
	echo 'Package: $(PKG_NAME)' > $(IPK_CONTROL_DIR)/control
	echo 'Version: $(PKG_VERSION)-$(PKG_REVISION)' >> $(IPK_CONTROL_DIR)/control
	echo 'Architecture: $(TARGET)' >> $(IPK_CONTROL_DIR)/control
	echo 'License: $(PKG_LICENSE)' >> $(IPK_CONTROL_DIR)/control
	echo 'URL: $(PKG_URL)' >> $(IPK_CONTROL_DIR)/control
	echo 'Maintainer: $(PKG_MAINTAINER)' >> $(IPK_CONTROL_DIR)/control
	echo 'Description: $(PKG_DESCRIPTION)' >> $(IPK_CONTROL_DIR)/control
	echo 'Section: net' >> $(IPK_CONTROL_DIR)/control
	echo 'Priority: optional' >> $(IPK_CONTROL_DIR)/control
	echo 'Conflicts: mt-c' >> $(IPK_CONTROL_DIR)/control
	# opkg ignores a full disk while unpacking. With the size in bytes, it refuses to start instead.
	echo "Installed-Size: $$(du -sb "$(ROOT_DIR)" | cut -f1)" >> $(IPK_CONTROL_DIR)/control
ifeq ($(PLATFORM),entware)
	@DEPS="libc, iptables, ca-bundle"; \
	if echo "$(TARGET)" | grep -q '_kn$$'; then \
		DEPS="$$DEPS, socat"; \
	fi; \
	echo "Depends: $$DEPS" >> $(IPK_CONTROL_DIR)/control
endif
ifeq ($(PLATFORM),openwrt)
	echo "Depends: libc, ca-bundle, iptables-nft, iptables-mod-conntrack-extra, kmod-ipt-nat, kmod-ipt-ipset, ip6tables-nft" >> $(IPK_CONTROL_DIR)/control
endif

	tar -C "$(IPK_CONTROL_DIR)" -czvf "$(IPK_DIR)/control.tar.gz" --owner=0 --group=0 .
	# opkg unpacks in this order. The template takes the place of the user's config until opkg puts that back,
	# so it goes last. install.sh relies on the daemon being the last file before it.
	{ \
		find "$(ROOT_DIR)" ! -name magitrickled ! -name config.yaml -printf './%P\n'; \
		find "$(ROOT_DIR)" -name magitrickled -printf './%P\n'; \
		find "$(ROOT_DIR)" -name config.yaml -printf './%P\n'; \
	} | tar -C "$(ROOT_DIR)" -czvf "$(IPK_DIR)/data.tar.gz" --owner=0 --group=0 --no-recursion -T -
	tar -C "$(IPK_DIR)" -czvf "$(BUILDS_DIR)/$(PKG_NAME)_$(PKG_VERSION)-$(PKG_REVISION)_$(UNIQUE_NAME).ipk" --owner=0 --group=0 ./debian-binary ./control.tar.gz ./data.tar.gz

package_apk: prepare_files $(BUILD_KEY_APK_SEC)
	rm -rf $(ROOT_APK_DIR)
	mkdir -p $(ROOT_APK_DIR)
	cp -r $(ROOT_DIR)/. $(ROOT_APK_DIR)/

	mkdir -p $(ROOT_APK_DIR)/lib/apk/packages
	if [ -f $(APK_DIR)/conffiles ]; then \
		cp $(APK_DIR)/conffiles $(ROOT_APK_DIR)/lib/apk/packages/$(PKG_NAME).conffiles; \
		for file in $$(cat $(ROOT_APK_DIR)/lib/apk/packages/$(PKG_NAME).conffiles); do \
			[ -f $(ROOT_APK_DIR)/$$file ] || continue; \
			csum=$$(sha256sum $(ROOT_APK_DIR)/$$file | cut -d' ' -f1); \
			echo "$$file $$csum" >> $(ROOT_APK_DIR)/lib/apk/packages/$(PKG_NAME).conffiles_static; \
		done; \
	fi
	(cd $(ROOT_APK_DIR) && find . -type f,l -printf "/%P\n") > $(ROOT_APK_DIR)/lib/apk/packages/$(PKG_NAME).list

	$(ROOT_WRAP) apk mkpkg \
		-I "name:$(PKG_NAME)" \
		-I "version:$(PKG_VERSION)-r$(PKG_REVISION)" \
		-I "description:$(PKG_DESCRIPTION)" \
		-I "arch:$(TARGET)" \
		-I "license:$(PKG_LICENSE)" \
		-I "origin:feeds/packages/feeds/magitrickle/net/$(PKG_NAME)" \
		-I "maintainer:$(PKG_MAINTAINER)" \
		-I "url:$(PKG_URL)" \
		-I "provider-priority:100" \
		-I "depends:libc ca-bundle iptables-nft iptables-mod-conntrack-extra kmod-ipt-nat kmod-ipt-ipset ip6tables-nft !mt-c" \
		-s "post-install:$(APK_DIR)/post-install.sh" \
		-s "pre-deinstall:$(APK_DIR)/pre-deinstall.sh" \
		-s "post-upgrade:$(APK_DIR)/post-upgrade.sh" \
		-F "$(ROOT_APK_DIR)" \
		-o "$(BUILDS_DIR)/$(PKG_NAME)_$(PKG_VERSION)-r$(PKG_REVISION)_$(UNIQUE_NAME).apk" \
		--sign "$(BUILD_KEY_APK_SEC)"

FORCE:
