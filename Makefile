.PHONY: dev dev-detach logs stop reset build smoke publish deploy pi-logs pi-restart pi-shell pin pin-reset pi-pin pi-pin-reset sync-catalog schema-lint backup restore pi-restore provision-binary image-builder image-build image-build-all

REGISTRY ?= ghcr.io/doimushome
IMAGE     = $(REGISTRY)/doimus-core
PI_HOST   = orangepi@doimus.local
GHCR_USER ?= matteocrippa
GHCR_TOKEN ?=
SMOKE_PORT ?= 18765

# ── Local Dev ──────────────────────────────────────────────────────

dev:
	docker compose up --build

dev-detach:
	docker compose up --build -d

logs:
	docker compose logs -f backend

stop:
	docker compose down

# Wipes the data volume (config.yaml, SQLite DB, plugins) and starts fresh.
# A new permanent pairing PIN is generated and written to pairing-pin.txt.
# Run `make reset` then `make dev` (or `make dev-detach && make pin`).
reset:
	docker compose down -v
	echo "Data volume wiped. Run 'make dev' to start fresh, then 'make pin' to get the new PIN."

# ── PIN (first run) ────────────────────────────────────────────────
#
# How the PIN works, where it is stored, and how to recover it are documented
# in README.md ("Pairing & the pairing code"). See `make pin`, `make pin-reset`,
# `make reset`.

pin:
	@docker compose exec backend cat /home/doimus/.doimus/pairing-pin.txt \
		|| echo "No pairing code on file. Run 'make pin-reset' to issue a new one."

# Issues a new pairing code in place (no data loss). Restarts the hub so the new
# code takes effect, then prints it.
pin-reset:
	docker compose exec backend go run ./cmd/doimus pin reset
	docker compose restart backend
	@echo "--- current pairing code ---"
	@$(MAKE) --no-print-directory pin

# ── Registry Sync ──────────────────────────────────────────────────
#
# backend/internal/catalog/catalog.json is the embedded fallback the hub serves
# when the GitHub registry (doimushome/doimus-plugins) is unreachable. It is a
# generated mirror of that repo's plugins.json — edit the registry, not this
# file, then run this target. It silently drifted once (19 of 31 plugins), which
# hid a dozen plugins from the app whenever GitHub was unreachable.

REGISTRY_REPO ?= ../doimus-plugins

sync-catalog:
	@test -f $(REGISTRY_REPO)/plugins.json || \
		{ echo "Registry not found at $(REGISTRY_REPO)/plugins.json — clone doimushome/doimus-plugins there, or set REGISTRY_REPO=<path>"; exit 1; }
	python3 -c 'import json,sys; \
		keys=["id","package_name","repository","display_name","description","category","icon","tags","permissions","license"]; \
		rows=[{k:e[k] for k in keys if k in e} for e in json.load(open(sys.argv[1]))]; \
		open(sys.argv[2],"w").write(json.dumps(rows,indent=2,ensure_ascii=False)+"\n")' \
		$(REGISTRY_REPO)/plugins.json backend/internal/catalog/catalog.json
	@echo "Synced backend/internal/catalog/catalog.json from $(REGISTRY_REPO)/plugins.json"

# Lints every sibling plugin repo's config.schema.json. The checked-in contract
# fixtures are linted by go test ./... in CI; this target covers the live fleet.
schema-lint:
	@test -n "$(abspath $(wildcard ../doimus-*/config.schema.json))" || \
		{ echo "No sibling plugin repos found; pass individual paths to go run ./cmd/schema-lint"; exit 1; }
	@cd backend && go run ./cmd/schema-lint $(abspath $(wildcard ../doimus-*/config.schema.json))

# ── Production Build ───────────────────────────────────────────────
# Requires: docker buildx create --name multiarch --use
#
# `build` is for local verification only: it loads a single-arch image into the
# local daemon and never touches the registry. It used to push to the same
# ghcr.io repo as CI using a divergent tag scheme (<short-sha> vs CI's
# <version>-<sha> and sha-<full-sha>) with no test gate, so a local run could
# overwrite :latest with an untested image.
#
# Publishing is `make publish`, which mirrors CI's tagging.

build:
	docker build \
		--target prod \
		-f backend/Dockerfile \
		-t doimus-core:local \
		--load \
		.
	@echo "Built doimus-core:local (not pushed)."
	@echo "Run 'make publish' to push multi-arch images to $(REGISTRY_REPO)."

# Runs the image `build` just produced, the way a flashed board runs it, and
# asserts it serves. Nothing else ever executes this artifact: CI's `container`
# job pushes :latest without running it, and the board pulls that tag, so a
# Dockerfile that builds but cannot start (missing runtime dep, bad uid,
# unwritable data dir) only shows up here — or on the board.
#
# SMOKE_PORT is overridable so this does not collide with a running `make dev`.
smoke: build
	PORT=$(SMOKE_PORT) ./scripts/smoke-image.sh doimus-core:local

# Multi-arch build and push. Tags match the CI pipeline so the two do not
# produce competing schemes for the same registry repo.
publish:
	docker buildx build \
		--platform linux/amd64,linux/arm64 \
		--target prod \
		-f backend/Dockerfile \
		-t $(IMAGE):latest \
		-t $(IMAGE):$(shell git rev-parse --short HEAD) \
		--push \
		.

# ── OrangePi Deployment ────────────────────────────────────────────
#
# DEPLOYMENT NOTES
# ----------------
# `make deploy` SSHes into the Pi, copies docker-compose.prod.yml to the device
# as /opt/doimus/docker-compose.yml — the path the shipped systemd unit reads —
# refreshes the systemd units from image-builder/files/, heals the data-dir
# ownership, then pulls the latest image and restarts the container in detached
# mode.
#
# Files are copied to /tmp and moved into place with sudo, because /opt/doimus
# is root-owned on both flashed and manually provisioned devices.
#
# Data volume: /opt/doimus/data (bind-mount, owned by uid 1000).
# This directory survives image updates and container restarts.
#
# WARNING — volume destruction scenarios:
#   If you manually remove /opt/doimus/data (or run a command that wipes it),
#   ALL device pairings, automations, plugin configs, and the pairing PIN will
#   be permanently lost. A new PIN will be generated on the next container
#   start and written to pairing-pin.txt. Run `make pi-pin` immediately after
#   to retrieve it before pairing.
#
#   To wipe intentionally (factory reset):
#     ssh orangepi@doimus.local "sudo rm -rf /opt/doimus/data"
#     make deploy
#     make pi-pin   # <-- retrieve the new PIN before opening the mobile app

deploy:
	scp docker-compose.prod.yml $(PI_HOST):/tmp/doimus-docker-compose.yml
	scp image-builder/files/doimus-provision.service \
		image-builder/files/doimus-docker.service \
		image-builder/files/doimus-wifi.service \
		image-builder/files/doimus-wifi.sh \
		image-builder/files/doimus-poweroff.path \
		image-builder/files/doimus-poweroff.service \
		image-builder/files/doimus-ssh-sync.path \
		image-builder/files/doimus-ssh-sync.service \
		image-builder/files/doimus-ssh-sync.timer \
		image-builder/files/doimus-ssh-sync.sh \
		image-builder/files/doimus-update.path \
		image-builder/files/doimus-update.service \
		image-builder/files/doimus-update.timer \
		image-builder/files/doimus-update.sh \
		$(PI_HOST):/tmp/
	ssh $(PI_HOST) "sudo mkdir -p /opt/doimus/data && \
		sudo chown 1000:1000 /opt/doimus/data && \
		sudo mv /tmp/doimus-docker-compose.yml /opt/doimus/docker-compose.yml && \
		sudo mv /tmp/doimus-provision.service /tmp/doimus-docker.service \
			/tmp/doimus-wifi.service \
			/tmp/doimus-poweroff.path /tmp/doimus-poweroff.service \
			/tmp/doimus-ssh-sync.path /tmp/doimus-ssh-sync.service \
			/tmp/doimus-ssh-sync.timer \
			/tmp/doimus-update.path /tmp/doimus-update.service \
			/tmp/doimus-update.timer /etc/systemd/system/ && \
		sudo mv /tmp/doimus-wifi.sh /tmp/doimus-ssh-sync.sh /tmp/doimus-update.sh /usr/local/bin/ && \
		sudo chmod 755 /usr/local/bin/doimus-wifi.sh /usr/local/bin/doimus-ssh-sync.sh /usr/local/bin/doimus-update.sh && \
		sudo systemctl daemon-reload && \
		sudo systemctl enable doimus-wifi.service && \
		sudo systemctl enable --now doimus-poweroff.path && \
		sudo systemctl enable --now doimus-ssh-sync.path && \
		sudo systemctl enable --now doimus-ssh-sync.timer && \
		sudo systemctl start doimus-ssh-sync.service && \
		sudo systemctl enable --now doimus-update.path && \
		sudo systemctl enable --now doimus-update.timer && \
		cd /opt/doimus && \
		echo "$(GHCR_TOKEN)" | docker login ghcr.io -u $(GHCR_USER) --password-stdin && \
		docker compose -f docker-compose.yml pull && \
		docker compose -f docker-compose.yml up -d"

pi-logs:
	ssh $(PI_HOST) "docker logs -f doimus-doimus-1"

pi-restart:
	ssh $(PI_HOST) "docker compose -f /opt/doimus/docker-compose.yml restart"

pi-shell:
	ssh $(PI_HOST) "docker exec -it doimus-doimus-1 /bin/bash"

pi-pin:
	@ssh $(PI_HOST) "cat /opt/doimus/data/pairing-pin.txt" \
		|| echo "No pairing code on file. Run 'make pi-pin-reset' to issue a new one."

# Issues a new pairing code in place on the Pi (no data loss), then restarts the
# hub so it takes effect and prints the new code. Restarts by container name, so
# it does not depend on where the compose file lives.
pi-pin-reset:
	ssh $(PI_HOST) "docker exec doimus-doimus-1 doimus pin reset"
	ssh $(PI_HOST) "docker restart doimus-doimus-1"
	@echo "--- current pairing code ---"
	@$(MAKE) --no-print-directory pi-pin

# ── Data Backup ────────────────────────────────────────────────────

# Pulls a hub archive from the Pi. The archive is produced by the hub's own
# `doimus backup`, so it is a consistent database snapshot with the server
# secrets removed — restoring it does not depend on this host's file layout.
backup:
	@file="doimus-backup-$$(date +%Y%m%d).doimus"; \
	ssh $(PI_HOST) "docker exec doimus-doimus-1 doimus backup -" > "$$file" && echo "Saved: $$file"

# Restores an archive into the development hub (ARCHIVE=<file.doimus>). The hub
# writes a safety copy of the current data, then restarts.
restore:
	@test -n "$(ARCHIVE)" || { echo "usage: make restore ARCHIVE=doimus-backup-YYYYMMDD.doimus"; exit 1; }
	docker compose cp $(ARCHIVE) backend:/tmp/doimus-restore.doimus
	docker compose exec backend doimus restore /tmp/doimus-restore.doimus
	docker compose restart backend
	@echo "Restored and restarted."

# Restores an archive into the production Pi (ARCHIVE=<file.doimus>).
pi-restore:
	@test -n "$(ARCHIVE)" || { echo "usage: make pi-restore ARCHIVE=doimus-backup-YYYYMMDD.doimus"; exit 1; }
	scp $(ARCHIVE) $(PI_HOST):/tmp/doimus-restore.doimus
	ssh $(PI_HOST) "docker cp /tmp/doimus-restore.doimus doimus-doimus-1:/tmp/doimus-restore.doimus && \
		docker exec doimus-doimus-1 doimus restore /tmp/doimus-restore.doimus && \
		docker restart doimus-doimus-1"
	@echo "Restored and restarted."

# ── BLE Provisioning Binary (cross-compile for OrangePi) ──────────

provision-binary:
	mkdir -p dist
	cd backend && \
	GOARCH=arm64 GOOS=linux CGO_ENABLED=0 \
		go build -ldflags="-s -w" -o ../dist/doimus-provision ./cmd/provision
	@echo "Built: dist/doimus-provision"

# ── IoT Disk Images ────────────────────────────────────────────────

IMAGE_TARGET ?= rpi
IMAGE_OUTPUT ?= doimus-$(IMAGE_TARGET)-iot-$(shell date +%Y%m%d).img.zst

image-builder:
	docker build -t doimus-image-builder image-builder/

image-build: image-builder provision-binary
	mkdir -p dist
	@test -f dist/doimus-core.tar || { \
		echo "FATAL: dist/doimus-core.tar missing — the image must carry the hub container."; \
		echo "       Build it: docker buildx build --platform linux/arm64 -t doimus-core:local --output type=docker,dest=dist/doimus-core.tar --target prod -f backend/Dockerfile ."; \
		exit 1; }
	docker run --privileged \
		-v $(CURDIR)/dist:/builder/output \
		-v $(CURDIR)/dist/doimus-provision:/builder/binary/doimus-provision:ro \
		-v $(CURDIR)/dist/doimus-core.tar:/builder/image/doimus-core.tar:ro \
		-v $(CURDIR)/docker-compose.prod.yml:/builder/files/docker-compose.yml:ro \
		$(if $(BASE_IMAGE),-v $(BASE_IMAGE):/builder/base.img:ro,) \
		--rm doimus-image-builder \
		--target $(IMAGE_TARGET) \
		--binary /builder/binary/doimus-provision \
		$(if $(BASE_IMAGE),--base-image /builder/base.img,) \
		--output /builder/output/$(IMAGE_OUTPUT)

image-build-all:
	$(MAKE) image-build IMAGE_TARGET=rpi
	$(MAKE) image-build IMAGE_TARGET=opi
