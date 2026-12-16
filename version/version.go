// Package version exposes build version information. Version is set at link
// time by the build system via -ldflags "-X".
package version

// Name is the overall name of the application at the Git repository level.
const Name = "reverse_exporter"

// Description is an overall description of its function.
const Description = `Prometheus exporter which merges metrics from multiple sources onto single endpoints`

//nolint:gochecknoglobals // overridden at link time
var Version = "v0.0.0-dev"
