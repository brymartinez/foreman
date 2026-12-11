BIN_DIR ?= $(HOME)/.local/bin
CONFIG_DIR ?= $(if $(FOREMAN_CONFIG),$(dir $(FOREMAN_CONFIG)),$(HOME)/.config/foreman)

.PHONY: setup build install config test

setup: install config

build:
	go build -o dist/foreman ./cmd/foreman

install: build
	mkdir -p $(BIN_DIR)
	@# Replace the file instead of overwriting it; macOS kills a binary rewritten in place.
	rm -f $(BIN_DIR)/foreman
	cp dist/foreman $(BIN_DIR)/foreman

# Keep existing routing and config files.
config:
	mkdir -p "$(CONFIG_DIR)"
	@dest="$(CONFIG_DIR:/=)/config.yaml"; \
	if [ -e "$$dest" ]; then echo "kept $$dest"; \
	else install -m 600 defaults/config.yaml "$$dest" && echo "wrote $$dest"; fi
	@dest="$(CONFIG_DIR:/=)/routing.yaml"; \
	if [ -e "$$dest" ]; then echo "kept $$dest"; \
	else cp defaults/routing.yaml "$$dest" && echo "wrote $$dest"; fi

test:
	go vet ./... && go test ./...
