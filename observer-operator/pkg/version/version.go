// Package version exposes the operator's build version.
//
// The value is injected at build time via:
//
//	-ldflags "-X github.com/redhat-sap/sap-data-intelligence/observer-operator/pkg/version.Version=<version>"
//
// It is used to stamp resources the operator creates (e.g. the
// sdi-observer/version label on the sdi-node-configurator assets), so that
// version tags never go stale in the embedded manifests.
package version

// Version holds the observer-operator version. It defaults to "unknown" for
// development builds (go run / go test) and is overridden via -ldflags when
// the release image is built.
var Version = "unknown"
