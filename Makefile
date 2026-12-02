.PHONY: test race fmt lint coverage build clean

test:
	go test -coverprofile='coverage.out' -covermode=atomic ./...

race:
	go test -race ./...

fmt:
	gofumpt -l -w .

lint:
	golangci-lint run ./...

coverage:test
	go tool cover -html=coverage.out -o coverage.html && \
	xdg-open coverage.html

build:
	go build ./...

clean:
	rm -f pipolinkcheck pipolinkcheck.exe coverage.html coverage.out
