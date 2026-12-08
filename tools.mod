module github.com/ieyoukan/mamela-proxmox

go 1.27

toolchain go1.27.3

// The Mamela CLI that generates and tests the Pome (`go tool -modfile=tools.mod mamela`: build.sh,
// proxmox/proxmox_test.go, proxmox/import_test.go): the Mamela of the Pome's dependency
// github.com/ieyoukan/mamela/pome/mamela. go.mod keeps the Mamela the provider program is built
// with (its provider kit), so that moving the Pome to a newer Mamela does not change
// pome/provider.wasm.
tool github.com/ieyoukan/mamela/cmd/mamela

require github.com/ieyoukan/mamela v0.0.0-20261208164209-4c3ab90424c7

require (
	github.com/BurntSushi/toml v1.6.0 // indirect
	github.com/aws/aws-sdk-go-v2 v1.48.0 // indirect
	github.com/aws/smithy-go v1.28.9 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.49.0 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.62.0 // indirect
)
