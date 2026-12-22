APP := lanroom
GOFLAGS := -trimpath -ldflags="-s -w"

.PHONY: build test race dist clean run

build:
	go build $(GOFLAGS) -o $(APP) .

run: build
	./$(APP)

test:
	go test ./...

race:
	go test -race ./...

dist:
	mkdir -p dist
	GOOS=darwin GOARCH=arm64 go build $(GOFLAGS) -o dist/$(APP)-darwin-arm64 .
	GOOS=darwin GOARCH=amd64 go build $(GOFLAGS) -o dist/$(APP)-darwin-amd64 .
	GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o dist/$(APP)-windows-amd64.exe .
	GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -o dist/$(APP)-linux-amd64 .

clean:
	rm -rf dist $(APP)
