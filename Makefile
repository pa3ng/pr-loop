BIN := $(shell go env GOPATH)/bin/pr-loop
PLIST := $(HOME)/Library/LaunchAgents/com.pa3ng.pr-loop.plist
LOG := $(HOME)/Library/Logs/pr-loop.log
# launchd starts with a bare PATH; the loop needs gh.
LAUNCH_PATH := $(dir $(shell command -v gh)):/usr/bin:/bin

.PHONY: check test install uninstall

check:
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test ./...

test:
	go test ./...

# Installs the binary and a launchd agent that ticks every 5 minutes.
install:
	go install ./cmd/pr-loop
	mkdir -p $(dir $(PLIST))
	sed -e 's|@BIN@|$(BIN)|' -e 's|@PATH@|$(LAUNCH_PATH)|' -e 's|@LOG@|$(LOG)|' launchd/com.pa3ng.pr-loop.plist.in > $(PLIST)
	launchctl bootout gui/$$(id -u) $(PLIST) 2>/dev/null || true
	launchctl bootstrap gui/$$(id -u) $(PLIST)

# Stops the agent. Delete ~/Library/LaunchAgents/com.pa3ng.pr-loop.plist by hand afterwards if you want it gone.
uninstall:
	launchctl bootout gui/$$(id -u) $(PLIST)
