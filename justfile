# Build the host program and the rescue system
build:
    go build -o bin/ab-lab ./cmd/ab-lab
    GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/rescue-init ./cmd/rescue-init
    bin/ab-lab build --init build/rescue-init

# Run the unit tests
test:
    go vet ./...
    go test ./...

# Flash an emulated SD card (Linux, needs QEMU)
test-emulator: build
    test/emulator.sh

# Delete downloads and unpacked images
clean-images:
    rm -rf build/images build/downloads
