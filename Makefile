.PHONY: build test vet run
build:
	go build -o spendgate ./cmd/spendgate
test:
	go test ./...
vet:
	go vet ./...
run: build
	./spendgate
