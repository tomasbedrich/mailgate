VERSION ?= $(shell git describe --tags --always --dirty)
LABEL := cz.tbedrich.mailgate
PLIST := $(HOME)/Library/LaunchAgents/$(LABEL).plist
BIN := /usr/local/bin/mailgate
# Self-signed code signing certificate from `make cert`. macOS ties privacy permissions to it, so
# they survive upgrades; an ad-hoc signature changes with every build and loses them.
SIGN_ID ?= mailgate

.PHONY: build dist licenses test install uninstall cert

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mailgate .
	@if security find-certificate -c "$(SIGN_ID)" >/dev/null 2>&1; then \
		codesign -f -s "$(SIGN_ID)" -i $(LABEL) -o runtime --entitlements entitlements.plist bin/mailgate; \
	else \
		echo "warning: no '$(SIGN_ID)' certificate (run make cert), signing ad hoc - permissions reset on every install"; \
		codesign -f -s - -i $(LABEL) -o runtime --entitlements entitlements.plist bin/mailgate; \
	fi

# What a release has: one program for Intel and Apple silicon, for Macs without Go.
dist: licenses
	rm -rf bin/mailgate-macos bin/mailgate-macos.zip
	mkdir -p bin/mailgate-macos
	GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mailgate-arm64 .
	GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mailgate-amd64 .
	lipo -create -output bin/mailgate-macos/mailgate bin/mailgate-arm64 bin/mailgate-amd64
	rm bin/mailgate-arm64 bin/mailgate-amd64
	codesign -f -s - -i $(LABEL) -o runtime bin/mailgate-macos/mailgate
	cp LICENSE bin/THIRD_PARTY_LICENSES.txt bin/mailgate-macos/
	cd bin && zip -qrX mailgate-macos.zip mailgate-macos && shasum -a 256 mailgate-macos.zip > SHA256SUMS

licenses:
	@mkdir -p bin
	@{ cat NOTICE.md; printf '\n==== Go ====\n\n'; cat "$$(go env GOROOT)/LICENSE"; } > bin/THIRD_PARTY_LICENSES.txt
	@go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . | sort -u | \
		while read -r path version dir; do \
			for f in "$$dir"/LICENSE*; do printf '\n==== %s %s: %s ====\n\n' "$$path" "$$version" "$${f##*/}"; cat "$$f" || exit 1; done; \
		done >> bin/THIRD_PARTY_LICENSES.txt

cert:
	@if security find-certificate -c "$(SIGN_ID)" >/dev/null 2>&1; then echo "certificate '$(SIGN_ID)' already exists"; exit 1; fi
	mkdir -p bin
	/usr/bin/openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=$(SIGN_ID)" \
		-addext "extendedKeyUsage=critical,codeSigning" -addext "keyUsage=critical,digitalSignature" \
		-addext "basicConstraints=critical,CA:false" -keyout bin/cert.key -out bin/cert.pem
	/usr/bin/openssl pkcs12 -export -inkey bin/cert.key -in bin/cert.pem -out bin/cert.p12 -passout pass:import
	security import bin/cert.p12 -k login.keychain -P import -T /usr/bin/codesign; status=$$?; \
		rm -f bin/cert.key bin/cert.p12; exit $$status

test:
	go vet ./... && go test ./...

install: build
	@if [ "$$(id -u)" -eq 0 ]; then echo "do not run make install as root"; exit 1; fi
	sudo mkdir -p /usr/local/bin
	@if [ "$$(stat -f %u /usr/local/bin)" != 0 ] || stat -f %Sp /usr/local/bin | grep -Eq '^d(....w|.......w)'; then \
		echo "/usr/local/bin must be root-owned and not group/other-writable"; exit 1; fi
	sudo install -o root -g wheel -m 0755 bin/mailgate $(BIN)
	mkdir -p $(HOME)/Library/LaunchAgents
	sed 's|@HOME@|$(HOME)|g' launchd/$(LABEL).plist > $(PLIST)
	-launchctl bootout gui/$$(id -u)/$(LABEL) 2>/dev/null
	launchctl bootstrap gui/$$(id -u) $(PLIST) || { sleep 1; launchctl bootstrap gui/$$(id -u) $(PLIST); }

uninstall:
	-launchctl bootout gui/$$(id -u)/$(LABEL) 2>/dev/null
	rm -f $(PLIST)
	sudo rm -f $(BIN)
	@echo "Manual cleanup:"
	@echo "  - claude mcp remove --scope user mailgate (once per Claude config dir)"
	@echo "  - remove mailgate from Privacy & Security > Full Disk Access, Accessibility and Automation"
