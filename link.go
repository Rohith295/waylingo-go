package waylingo

// Links the prebuilt Rust library for this platform. Each release puts one static
// library per platform under lib/.

// #cgo CFLAGS: -I${SRCDIR}
// #cgo darwin,arm64 LDFLAGS: -L${SRCDIR}/lib/darwin_arm64
// #cgo darwin,amd64 LDFLAGS: -L${SRCDIR}/lib/darwin_amd64
// #cgo linux,amd64 LDFLAGS: -L${SRCDIR}/lib/linux_amd64
// #cgo linux,arm64 LDFLAGS: -L${SRCDIR}/lib/linux_arm64
// #cgo LDFLAGS: -lwaylingo_ffi
// #cgo darwin LDFLAGS: -framework Security -framework CoreFoundation -framework SystemConfiguration
// #cgo linux LDFLAGS: -lm -ldl -lpthread
import "C"
