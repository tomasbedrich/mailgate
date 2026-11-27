VERSION ?= $(shell git describe --always --dirty)
LABEL := cz.tbedrich.mailgate
PLIST := $(HOME)/Library/LaunchAgents/$(LABEL).plist
BIN := /usr/local/bin/mailgate

.PHONY: build test install uninstall

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mailgate .
	codesign -f -s - -i $(LABEL) -o runtime --entitlements entitlements.plist bin/mailgate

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
	@echo "  - claude mcp remove --scope user apple-mail (once per Claude config dir)"
	@echo "  - remove mailgate from Privacy & Security > Full Disk Access, Accessibility and Automation"
